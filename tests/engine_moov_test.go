package gezi_tests

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gezi/core/tlstransport"
	"gezi/engine"
)

func makeMP4Box32(boxType string, payload []byte) []byte {
	size := uint32(8 + len(payload))
	out := make([]byte, size)
	binary.BigEndian.PutUint32(out[0:4], size)
	copy(out[4:8], boxType)
	copy(out[8:], payload)
	return out
}

func makeMP4Box64Header(boxType string, totalBoxSize uint64) []byte {
	out := make([]byte, 16)
	binary.BigEndian.PutUint32(out[0:4], 1) // largesize marker
	copy(out[4:8], boxType)
	binary.BigEndian.PutUint64(out[8:16], totalBoxSize)
	return out
}

func TestMP4MoovPureByteParsing(t *testing.T) {
	if !engine.LooksLikeMP4("movie.MP4") || !engine.LooksLikeMP4("https://cdn.example.com/a.mov?auth_key=1") || !engine.LooksLikeMP4("clip.m4v") {
		t.Fatal("LooksLikeMP4 failed on valid extensions")
	}
	if engine.LooksLikeMP4("archive.zip") || engine.LooksLikeMP4("video.mkv") {
		t.Fatal("LooksLikeMP4 false positive")
	}

	// 1) Faststart (ftyp -> moov -> mdat): 应返回 false 跳过预取
	var faststart bytes.Buffer
	faststart.Write(makeMP4Box32("ftyp", make([]byte, 16)))
	faststart.Write(makeMP4Box32("moov", make([]byte, 64)))
	faststart.Write(makeMP4Box32("mdat", make([]byte, 1024)))
	if _, ok := engine.TryFindMdatEnd(faststart.Bytes(), int64(faststart.Len())); ok {
		t.Fatal("faststart MP4 must return false from TryFindMdatEnd")
	}

	// 2) 非 faststart 32 位 mdat + free + moov 在尾部
	ftyp := makeMP4Box32("ftyp", make([]byte, 24)) // 32 bytes
	mdatPayloadLen := 200_000
	mdatHdr := make([]byte, 8)
	binary.BigEndian.PutUint32(mdatHdr[0:4], uint32(8+mdatPayloadLen))
	copy(mdatHdr[4:8], "mdat")
	freeBox := makeMP4Box32("free", make([]byte, 16)) // 24 bytes
	moovBox := makeMP4Box32("moov", bytes.Repeat([]byte{0xAB}, 4096))

	totalSize := int64(len(ftyp) + 8 + mdatPayloadLen + len(freeBox) + len(moovBox))
	head := append(append([]byte{}, ftyp...), mdatHdr...)
	mdatEnd, ok := engine.TryFindMdatEnd(head, totalSize)
	wantMdatEnd := int64(len(ftyp) + 8 + mdatPayloadLen)
	if !ok || mdatEnd != wantMdatEnd {
		t.Fatalf("TryFindMdatEnd 32-bit = (%d, %v), want (%d, true)", mdatEnd, ok, wantMdatEnd)
	}

	tail := append(append([]byte{}, freeBox...), moovBox...)
	info, ok := engine.TryFindMoovInTail(tail, mdatEnd, totalSize)
	if !ok || !info.IsAtTail || info.Offset != wantMdatEnd+int64(len(freeBox)) || info.Size != int64(len(moovBox)) {
		t.Fatalf("TryFindMoovInTail = (%+v, %v)", info, ok)
	}

	// 3) 64 位 largesize (size == 1) mdat（如 >4GB 大视频）
	const largeMdatSize uint64 = 5 * 1024 * 1024 * 1024 // 5 GB
	const largeTotalSize int64 = 32 + int64(largeMdatSize) + 200_000
	head64 := append(append([]byte{}, ftyp...), makeMP4Box64Header("mdat", largeMdatSize)...)
	mdatEnd64, ok64 := engine.TryFindMdatEnd(head64, largeTotalSize)
	if !ok64 || mdatEnd64 != 32+int64(largeMdatSize) {
		t.Fatalf("TryFindMdatEnd 64-bit = (%d, %v), want (%d, true)", mdatEnd64, ok64, 32+int64(largeMdatSize))
	}
}

func TestMP4MoovPrefetchOversizedTailWriteAt(t *testing.T) {
	// 构造真实合成非 faststart MP4：ftyp + 128KB mdat + 160KB (>128KB TailProbeBytes) moov！
	// 验证 PrefetchMP4Moov 自动执行 64KB 探头 + 128KB 探尾 + 精确补读剩余 32KB moov 并 WriteAt 原偏移。
	ftyp := makeMP4Box32("ftyp", []byte("isom0000isommp41"))
	mdat := makeMP4Box32("mdat", bytes.Repeat([]byte{0x11}, 128*1024))
	moovPayload := make([]byte, 160*1024)
	for i := range moovPayload {
		moovPayload[i] = byte((i*31 + 7) & 0xFF)
	}
	moov := makeMP4Box32("moov", moovPayload)

	var fileBuf bytes.Buffer
	fileBuf.Write(ftyp)
	fileBuf.Write(mdat)
	moovOffset := int64(fileBuf.Len())
	fileBuf.Write(moov)
	fullData := fileBuf.Bytes()

	srv, _, tr := newMemTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if !strings.HasPrefix(rng, "bytes=") {
			w.Header().Set("Content-Length", strconv.Itoa(len(fullData)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fullData)
			return
		}
		parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
		s, _ := strconv.ParseInt(parts[0], 10, 64)
		e, _ := strconv.ParseInt(parts[1], 10, 64)
		if e >= int64(len(fullData)) {
			e = int64(len(fullData)) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s, e, len(fullData)))
		w.Header().Set("Content-Length", strconv.FormatInt(e-s+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(fullData[s : e+1])
	}))
	defer func() {
		tr.CloseIdleConnections()
		srv.Close()
	}()

	dest := filepath.Join(t.TempDir(), "sample.mp4")
	storage, err := engine.OpenSharedFileStorage(dest)
	if err != nil {
		t.Fatalf("OpenSharedFileStorage: %v", err)
	}
	defer storage.Close()
	if err := storage.EnsureLength(int64(len(fullData))); err != nil {
		t.Fatalf("EnsureLength: %v", err)
	}

	info, ok := engine.PrefetchMP4Moov(
		context.Background(),
		tr,
		tlstransport.ChunkRequest{URL: srv.URL + "/sample.mp4", Timeout: 5 * time.Second},
		int64(len(fullData)),
		storage,
		5*time.Second,
	)
	if !ok || info == nil || info.Offset != moovOffset || info.Size != int64(len(moov)) {
		t.Fatalf("PrefetchMP4Moov = (%+v, %v), want offset=%d size=%d", info, ok, moovOffset, len(moov))
	}
	_ = storage.Sync()

	// 读取目标文件尾部偏移处的字节，验证 160KB moov 逐字节精确落盘
	diskBytes, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(diskBytes[moovOffset:moovOffset+int64(len(moov))], moov) {
		t.Fatal("prefetched moov bytes on disk do NOT match source moov")
	}
}
