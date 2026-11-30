// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

#ifndef GEZI_SHELL_DARWIN_H
#define GEZI_SHELL_DARWIN_H

void gezi_darwin_run(const char *mainURL, const char *miniURL, const char *webURL, int hasMiniPos, double miniLeft, double miniTop);
void gezi_darwin_show_main(void);
void gezi_darwin_notify_if_hidden(const char *title, const char *body);
void gezi_darwin_refresh_tray(void);
void gezi_darwin_quit(void);

#endif
