// GeZi-Web —— 多网盘高并发下载器
// Copyright (C) 2026  GeZi contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build darwin && cgo

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <QuartzCore/QuartzCore.h>

#include "shell_darwin.h"
#include "_cgo_export.h"

static const CGFloat kMainDefaultW = 1240.0;
static const CGFloat kMainDefaultH = 780.0;
static const CGFloat kMainMinW     = 900.0;
static const CGFloat kMainMinH     = 640.0;
static const CGFloat kMiniWidth    = 250.0;
static const CGFloat kMiniHeight   = 152.0;

// -------------------- 非抢占式后台轻通知悬浮卡（6秒淡出，悬停暂停，点击唤醒主窗） --------------------

@interface GeZiToastPanel : NSPanel
@end

@implementation GeZiToastPanel
- (BOOL)canBecomeKeyWindow { return NO; }
- (BOOL)canBecomeMainWindow { return NO; }
@end

@interface GeZiToastView : NSView
@property (nonatomic, copy) void (^onHoverChanged)(BOOL hovering);
@property (nonatomic, copy) void (^onClicked)(void);
@property (nonatomic, strong) NSTrackingArea *trackingArea;
@end

@implementation GeZiToastView
- (void)updateTrackingAreas {
    [super updateTrackingAreas];
    if (self.trackingArea) {
        [self removeTrackingArea:self.trackingArea];
    }
    NSTrackingAreaOptions opts = NSTrackingMouseEnteredAndExited | NSTrackingActiveAlways | NSTrackingInVisibleRect;
    self.trackingArea = [[NSTrackingArea alloc] initWithRect:self.bounds options:opts owner:self userInfo:nil];
    [self addTrackingArea:self.trackingArea];
}

- (void)mouseEntered:(NSEvent *)event {
    if (self.onHoverChanged) self.onHoverChanged(YES);
}

- (void)mouseExited:(NSEvent *)event {
    if (self.onHoverChanged) self.onHoverChanged(NO);
}

- (void)mouseDown:(NSEvent *)event {
    if (self.onClicked) self.onClicked();
}
@end

// -------------------- 迷你无边框置顶小窗（允许成为 Key 接收按钮点击与拖拽） --------------------

@interface GeZiMiniPanel : NSPanel
@end

@implementation GeZiMiniPanel
- (BOOL)canBecomeKeyWindow { return YES; }
- (BOOL)canBecomeMainWindow { return NO; }
@end

// -------------------- 主应用委托（状态栏 + 主窗 + 迷你窗 + 剪贴板监听 + 轻通知） --------------------

@interface GeZiAppDelegate : NSObject <NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate, WKScriptMessageHandler, NSMenuDelegate>

@property (nonatomic, copy) NSString *mainURL;
@property (nonatomic, copy) NSString *miniURL;
@property (nonatomic, copy) NSString *webURL;
@property (nonatomic, assign) BOOL hasMiniPos;
@property (nonatomic, assign) CGFloat miniLeft;
@property (nonatomic, assign) CGFloat miniTop;

@property (nonatomic, strong) NSWindow *mainWindow;
@property (nonatomic, strong) WKWebView *mainWebView;

@property (nonatomic, strong) GeZiMiniPanel *miniWindow;
@property (nonatomic, strong) WKWebView *miniWebView;

@property (nonatomic, strong) NSStatusItem *statusItem;
@property (nonatomic, strong) NSTimer *trayClickTimer;

@property (nonatomic, strong) NSTimer *clipboardTimer;
@property (nonatomic, assign) NSInteger lastPasteboardCount;

@property (nonatomic, strong) GeZiToastPanel *toastPanel;
@property (nonatomic, strong) NSTextField *toastTitleLabel;
@property (nonatomic, strong) NSTextField *toastBodyLabel;
@property (nonatomic, strong) NSTimer *toastTimer;
@property (nonatomic, assign) BOOL hasShownFirstMinimizeToast;
@property (nonatomic, assign) BOOL quitting;

- (void)showMainWindow;
- (void)hideMainWindowWithFirstHint:(BOOL)allowHint;
- (void)toggleMiniWindow;
- (void)hideMiniWindow;
- (void)showToastIfHiddenWithTitle:(NSString *)title body:(NSString *)body;
- (void)confirmAndQuit;
- (void)performFinalQuit;
@end

static GeZiAppDelegate *gDelegate = nil;

@implementation GeZiAppDelegate

- (void)applicationDidFinishLaunching:(NSNotification *)notification {
    [self setupMainMenu];
    [self setupStatusItem];
    [self setupMainWindow];
    [self setupMiniWindow];
    [self setupToastPanel];
    [self startClipboardWatcher];

    [self showMainWindow];
}

- (BOOL)applicationShouldTerminateAfterLastWindowClosed:(NSApplication *)sender {
    return NO;
}

- (BOOL)applicationShouldHandleReopen:(NSApplication *)sender hasVisibleWindows:(BOOL)flag {
    [self showMainWindow];
    return YES;
}

- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication *)sender {
    if (self.quitting) {
        return NSTerminateNow;
    }
    [self confirmAndQuit];
    return NSTerminateCancel;
}

#pragma mark - 标准菜单栏（保障 Cmd+C/V/X/A/Z 与 Cmd+Q/W 在 WKWebView 中完整生效）

- (void)setupMainMenu {
    NSMenu *mainMenu = [[NSMenu alloc] init];

    // 应用菜单
    NSMenuItem *appItem = [[NSMenuItem alloc] init];
    [mainMenu addItem:appItem];
    NSMenu *appMenu = [[NSMenu alloc] initWithTitle:@"鸽子下载"];
    [appMenu addItemWithTitle:@"隐藏 鸽子下载" action:@selector(hide:) keyEquivalent:@"h"];
    [appMenu addItem:[NSMenuItem separatorItem]];
    NSMenuItem *quitItem = [[NSMenuItem alloc] initWithTitle:@"退出 鸽子下载" action:@selector(onMenuQuit:) keyEquivalent:@"q"];
    quitItem.target = self;
    [appMenu addItem:quitItem];
    appItem.submenu = appMenu;

    // 编辑菜单（WKWebView 复制粘贴必备）
    NSMenuItem *editItem = [[NSMenuItem alloc] init];
    [mainMenu addItem:editItem];
    NSMenu *editMenu = [[NSMenu alloc] initWithTitle:@"编辑"];
    [editMenu addItemWithTitle:@"撤销" action:@selector(undo:) keyEquivalent:@"z"];
    NSMenuItem *redoItem = [[NSMenuItem alloc] initWithTitle:@"重做" action:@selector(redo:) keyEquivalent:@"Z"];
    redoItem.keyEquivalentModifierMask = NSEventModifierFlagCommand | NSEventModifierFlagShift;
    [editMenu addItem:redoItem];
    [editMenu addItem:[NSMenuItem separatorItem]];
    [editMenu addItemWithTitle:@"剪切" action:@selector(cut:) keyEquivalent:@"x"];
    [editMenu addItemWithTitle:@"拷贝" action:@selector(copy:) keyEquivalent:@"c"];
    [editMenu addItemWithTitle:@"粘贴" action:@selector(paste:) keyEquivalent:@"v"];
    [editMenu addItemWithTitle:@"全选" action:@selector(selectAll:) keyEquivalent:@"a"];
    editItem.submenu = editMenu;

    // 窗口菜单
    NSMenuItem *winItem = [[NSMenuItem alloc] init];
    [mainMenu addItem:winItem];
    NSMenu *winMenu = [[NSMenu alloc] initWithTitle:@"窗口"];
    [winMenu addItemWithTitle:@"最小化" action:@selector(performMiniaturize:) keyEquivalent:@"m"];
    NSMenuItem *closeItem = [[NSMenuItem alloc] initWithTitle:@"关闭窗口" action:@selector(onKeyCloseWindow:) keyEquivalent:@"w"];
    closeItem.target = self;
    [winMenu addItem:closeItem];
    winItem.submenu = winMenu;

    [NSApp setMainMenu:mainMenu];
}

- (void)onKeyCloseWindow:(id)sender {
    if (self.miniWindow && self.miniWindow.isKeyWindow) {
        [self hideMiniWindow];
        return;
    }
    [self handleMainCloseRequest];
}

#pragma mark - 顶部菜单栏状态栏图标（矢量模板图标 + 左单小窗 / 左双主窗 / 右键菜单）

- (NSImage *)makeTrayTemplateIcon {
    NSSize size = NSMakeSize(18.0, 18.0);
    NSImage *img = [NSImage imageWithSize:size flipped:NO drawingHandler:^BOOL(NSRect dstRect) {
        [[NSColor blackColor] setStroke];
        NSBezierPath *path = [NSBezierPath bezierPath];
        path.lineWidth = 1.75;
        path.lineCapStyle = NSLineCapStyleRound;
        path.lineJoinStyle = NSLineJoinStyleRound;

        // 向下箭头主干
        [path moveToPoint:NSMakePoint(9.0, 15.2)];
        [path lineToPoint:NSMakePoint(9.0, 6.2)];
        // 箭头双翼
        [path moveToPoint:NSMakePoint(4.8, 10.0)];
        [path lineToPoint:NSMakePoint(9.0, 5.8)];
        [path lineToPoint:NSMakePoint(13.2, 10.0)];
        // 底线托盘
        [path moveToPoint:NSMakePoint(3.4, 3.0)];
        [path lineToPoint:NSMakePoint(14.6, 3.0)];

        [path stroke];
        return YES;
    }];
    [img setTemplate:YES];
    return img;
}

- (void)setupStatusItem {
    self.statusItem = [[NSStatusBar systemStatusBar] statusItemWithLength:NSVariableStatusItemLength];
    NSStatusBarButton *btn = self.statusItem.button;
    if (btn) {
        btn.image = [self makeTrayTemplateIcon];
        btn.toolTip = @"鸽子下载（单击切换小窗 · 双击打开主窗 · 右键菜单）";
        btn.target = self;
        btn.action = @selector(onStatusItemClicked:);
        [btn sendActionOn:(NSEventMaskLeftMouseUp | NSEventMaskRightMouseUp)];
    }
}

- (void)onStatusItemClicked:(id)sender {
    NSEvent *ev = [NSApp currentEvent];
    BOOL isRight = (ev.type == NSEventTypeRightMouseUp) ||
                   ((ev.modifierFlags & NSEventModifierFlagControl) != 0);
    if (isRight) {
        [self cancelTrayClickTimer];
        [self showTrayContextMenu];
        return;
    }

    // 220ms 消抖分流：单击开关 250px 小窗，双击唤醒主窗口
    if (self.trayClickTimer != nil || ev.clickCount >= 2) {
        [self cancelTrayClickTimer];
        [self showMainWindow];
        return;
    }

    self.trayClickTimer = [NSTimer scheduledTimerWithTimeInterval:0.22
                                                           target:self
                                                         selector:@selector(onTraySingleClickFired:)
                                                         userInfo:nil
                                                          repeats:NO];
}

- (void)cancelTrayClickTimer {
    if (self.trayClickTimer) {
        [self.trayClickTimer invalidate];
        self.trayClickTimer = nil;
    }
}

- (void)onTraySingleClickFired:(NSTimer *)timer {
    self.trayClickTimer = nil;
    [self toggleMiniWindow];
}

- (void)showTrayContextMenu {
    int active = 0, paused = 0, total = 0;
    goDesktopGetTaskSummary(&active, &paused, &total);

    NSMenu *menu = [[NSMenu alloc] init];
    menu.delegate = self;

    NSMenuItem *openMain = [[NSMenuItem alloc] initWithTitle:@"显示主窗口" action:@selector(onMenuShowMain:) keyEquivalent:@""];
    openMain.target = self;
    [menu addItem:openMain];

    BOOL miniVis = (self.miniWindow && self.miniWindow.isVisible);
    NSMenuItem *toggleMini = [[NSMenuItem alloc] initWithTitle:(miniVis ? @"隐藏小窗" : @"显示小窗")
                                                        action:@selector(onMenuToggleMini:)
                                                 keyEquivalent:@""];
    toggleMini.target = self;
    toggleMini.state = miniVis ? NSControlStateValueOn : NSControlStateValueOff;
    [menu addItem:toggleMini];

    NSMenuItem *pauseResume = nil;
    if (active > 0) {
        pauseResume = [[NSMenuItem alloc] initWithTitle:[NSString stringWithFormat:@"暂停全部（%d）", active]
                                                 action:@selector(onMenuPauseAll:)
                                          keyEquivalent:@""];
        pauseResume.target = self;
    } else if (paused > 0) {
        pauseResume = [[NSMenuItem alloc] initWithTitle:[NSString stringWithFormat:@"恢复全部（%d）", paused]
                                                 action:@selector(onMenuResumeAll:)
                                          keyEquivalent:@""];
        pauseResume.target = self;
    } else {
        pauseResume = [[NSMenuItem alloc] initWithTitle:@"暂停全部" action:nil keyEquivalent:@""];
        pauseResume.enabled = NO;
    }
    [menu addItem:pauseResume];

    NSMenuItem *openWeb = [[NSMenuItem alloc] initWithTitle:@"在浏览器中打开 WebUI"
                                                     action:@selector(onMenuOpenWebUI:)
                                              keyEquivalent:@""];
    openWeb.target = self;
    [menu addItem:openWeb];

    [menu addItem:[NSMenuItem separatorItem]];

    NSMenuItem *quitItem = [[NSMenuItem alloc] initWithTitle:@"退出" action:@selector(onMenuQuit:) keyEquivalent:@""];
    quitItem.target = self;
    [menu addItem:quitItem];

    self.statusItem.menu = menu;
    [self.statusItem.button performClick:nil];
}

- (void)menuDidClose:(NSMenu *)menu {
    // 菜单关闭后立刻解绑 statusItem.menu，保障后续左键单击/双击事件继续走自定义回调
    self.statusItem.menu = nil;
}

- (void)onMenuShowMain:(id)sender { [self showMainWindow]; }
- (void)onMenuToggleMini:(id)sender { [self toggleMiniWindow]; }
- (void)onMenuPauseAll:(id)sender { goDesktopPauseAll(); }
- (void)onMenuResumeAll:(id)sender { goDesktopResumeAll(); }
- (void)onMenuOpenWebUI:(id)sender {
    if (self.webURL.length > 0) {
        goDesktopOpenBrowser((char *)self.webURL.UTF8String);
    }
}
- (void)onMenuQuit:(id)sender { [self confirmAndQuit]; }

#pragma mark - 共享 WKWebView 桥接配置

- (WKWebViewConfiguration *)makeWebViewConfig {
    WKWebViewConfiguration *cfg = [[WKWebViewConfiguration alloc] init];
    WKUserContentController *ucc = [[WKUserContentController alloc] init];

    NSString *bridgeJS =
        @"window.__GEZI_DESKTOP__ = {"
        @"  platform: 'darwin',"
        @"  windowAction: function(action, payload) {"
        @"    try { window.webkit.messageHandlers.geziDesktop.postMessage({ action: String(action || ''), payload: payload || {} }); } catch (e) {}"
        @"  }"
        @"};";
    WKUserScript *script = [[WKUserScript alloc] initWithSource:bridgeJS
                                                  injectionTime:WKUserScriptInjectionTimeAtDocumentStart
                                               forMainFrameOnly:YES];
    [ucc addUserScript:script];
    [ucc addScriptMessageHandler:self name:@"geziDesktop"];
    cfg.userContentController = ucc;
    return cfg;
}

#pragma mark - 无边框圆角原生主窗口（1240x780，最小 900x640）

- (void)setupMainWindow {
    NSRect frame = NSMakeRect(0, 0, kMainDefaultW, kMainDefaultH);
    NSWindowStyleMask mask = NSWindowStyleMaskTitled |
                             NSWindowStyleMaskClosable |
                             NSWindowStyleMaskMiniaturizable |
                             NSWindowStyleMaskResizable |
                             NSWindowStyleMaskFullSizeContentView;
    self.mainWindow = [[NSWindow alloc] initWithContentRect:frame
                                                  styleMask:mask
                                                    backing:NSBackingStoreBuffered
                                                      defer:NO];
    self.mainWindow.title = @"鸽子下载";
    self.mainWindow.titleVisibility = NSWindowTitleHidden;
    self.mainWindow.titlebarAppearsTransparent = YES;
    self.mainWindow.minSize = NSMakeSize(kMainMinW, kMainMinH);
    self.mainWindow.releasedWhenClosed = NO;
    self.mainWindow.delegate = self;

    // 隐藏系统默认红绿灯，与 WebUI 36px 顶部标题栏无缝融合
    [[self.mainWindow standardWindowButton:NSWindowCloseButton] setHidden:YES];
    [[self.mainWindow standardWindowButton:NSWindowMiniaturizeButton] setHidden:YES];
    [[self.mainWindow standardWindowButton:NSWindowZoomButton] setHidden:YES];

    [self.mainWindow center];

    WKWebViewConfiguration *cfg = [self makeWebViewConfig];
    self.mainWebView = [[WKWebView alloc] initWithFrame:self.mainWindow.contentView.bounds configuration:cfg];
    self.mainWebView.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
    self.mainWebView.navigationDelegate = self;
    self.mainWebView.UIDelegate = self;
    [self.mainWindow.contentView addSubview:self.mainWebView];

    NSURL *u = [NSURL URLWithString:self.mainURL];
    if (u) {
        [self.mainWebView loadRequest:[NSURLRequest requestWithURL:u]];
    }
}

- (void)showMainWindow {
    if (!self.mainWindow) return;
    [self hideToastNow];
    if (self.mainWindow.isMiniaturized) {
        [self.mainWindow deminiaturize:nil];
    }
    [self.mainWindow makeKeyAndOrderFront:nil];
    [NSApp activateIgnoringOtherApps:YES];

    // 唤醒时通知前端拉取后台期间预解析好的剪贴板分享与最新设置
    [self.mainWebView evaluateJavaScript:@"if (window.__geziOnShowMain) window.__geziOnShowMain();"
                       completionHandler:nil];
}

- (void)hideMainWindowWithFirstHint:(BOOL)allowHint {
    if (!self.mainWindow) return;
    [self.mainWindow orderOut:nil];
    if (allowHint && !self.hasShownFirstMinimizeToast) {
        self.hasShownFirstMinimizeToast = YES;
        [self showToastIfHiddenWithTitle:@"鸽子下载仍在后台运行"
                                    body:@"双击状态栏图标重新打开，右键可选退出"];
    }
}

- (BOOL)windowShouldClose:(NSWindow *)sender {
    if (sender == self.mainWindow) {
        [self handleMainCloseRequest];
        return NO;
    }
    if (sender == self.miniWindow) {
        [self hideMiniWindow];
        return NO;
    }
    return YES;
}

- (void)windowDidResize:(NSNotification *)notification {
    if (notification.object == self.mainWindow) {
        BOOL zoomed = self.mainWindow.isZoomed || ((self.mainWindow.styleMask & NSWindowStyleMaskFullScreen) != 0);
        NSString *js = [NSString stringWithFormat:@"window.postMessage({type:'gezi-window-state', maximized:%@}, '*');",
                        zoomed ? @"true" : @"false"];
        [self.mainWebView evaluateJavaScript:js completionHandler:nil];
    }
}

- (void)windowDidMove:(NSNotification *)notification {
    if (notification.object == self.miniWindow && self.miniWindow.isVisible) {
        NSRect f = self.miniWindow.frame;
        self.hasMiniPos = YES;
        self.miniLeft = f.origin.x;
        self.miniTop = f.origin.y;
        goDesktopSaveMiniPos((double)f.origin.x, (double)f.origin.y);
    }
}

#pragma mark - 关闭策略（1:1 对齐 MainWindow.Tray.cs）

- (void)handleMainCloseRequest {
    int action = goDesktopGetCloseAction();
    if (action == 1) {
        [self hideMainWindowWithFirstHint:YES];
        return;
    }
    if (action == 2) {
        [self confirmAndQuit];
        return;
    }

    // 默认 ask：原生 NSAlert 询问，勾选「此后不再提示」自动写回 Settings.OnCloseAction
    NSAlert *alert = [[NSAlert alloc] init];
    alert.alertStyle = NSAlertStyleInformational;
    alert.messageText = @"关闭窗口";
    alert.informativeText = @"最小化后仍在后台下载，彻底退出请右键状态栏图标选「退出」。\n直接退出会中断下载，已下部分保留，下次可续传。";
    [alert addButtonWithTitle:@"最小化到状态栏"];
    [alert addButtonWithTitle:@"直接退出"];
    [alert addButtonWithTitle:@"取消"];
    alert.showsSuppressionButton = YES;
    alert.suppressionButton.title = @"此后不再提示";

    NSModalResponse resp = [alert runModal];
    BOOL remember = (alert.suppressionButton.state == NSControlStateValueOn);
    if (resp == NSAlertFirstButtonReturn) {
        if (remember) goDesktopSaveCloseAction(1);
        [self hideMainWindowWithFirstHint:YES];
    } else if (resp == NSAlertSecondButtonReturn) {
        if (remember) goDesktopSaveCloseAction(2);
        [self confirmAndQuit];
    }
}

- (void)confirmAndQuit {
    if (self.quitting) return;
    int active = 0, paused = 0, total = 0;
    goDesktopGetTaskSummary(&active, &paused, &total);
    if (active > 0) {
        [NSApp activateIgnoringOtherApps:YES];
        NSAlert *alert = [[NSAlert alloc] init];
        alert.alertStyle = NSAlertStyleWarning;
        alert.messageText = [NSString stringWithFormat:@"仍有 %d 个任务正在下载，确定要退出吗？", active];
        alert.informativeText = @"直接退出会中断当前传输，已下载部分将保留断点，下次启动可继续续传。";
        [alert addButtonWithTitle:@"直接退出"];
        [alert addButtonWithTitle:@"取消"];
        if ([alert runModal] != NSAlertFirstButtonReturn) {
            return;
        }
    }
    [self performFinalQuit];
}

- (void)performFinalQuit {
    if (self.quitting) return;
    self.quitting = YES;

    [self cancelTrayClickTimer];
    if (self.clipboardTimer) {
        [self.clipboardTimer invalidate];
        self.clipboardTimer = nil;
    }
    [self hideToastNow];

    if (self.miniWindow && self.miniWindow.isVisible) {
        NSRect f = self.miniWindow.frame;
        goDesktopSaveMiniPos((double)f.origin.x, (double)f.origin.y);
    }

    // 主动停止两个 WebView 加载并立刻隐藏全部窗口与状态栏图标，实现 0ms 视觉秒退
    if (self.mainWebView) {
        [self.mainWebView stopLoading];
    }
    if (self.miniWebView) {
        [self.miniWebView stopLoading];
    }
    if (self.mainWindow) {
        [self.mainWindow orderOut:nil];
    }
    if (self.miniWindow) {
        [self.miniWindow orderOut:nil];
    }
    if (self.statusItem) {
        [[NSStatusBar systemStatusBar] removeStatusItem:self.statusItem];
        self.statusItem = nil;
    }

    // 后台线程完成 Go 引擎断点刷盘与停机，绝不阻塞 AppKit 主事件循环触发彩虹转圈
    dispatch_async(dispatch_get_global_queue(QOS_CLASS_USER_INITIATED, 0), ^{
        goDesktopOnQuit();
        dispatch_async(dispatch_get_main_queue(), ^{
            [NSApp terminate:nil];
        });
    });
}

#pragma mark - 250px 置顶悬浮迷你小窗（跨桌面可见 + 坐标记忆）

- (NSPoint)resolveMiniOrigin {
    NSScreen *screen = [NSScreen mainScreen] ?: [[NSScreen screens] firstObject];
    NSRect vf = screen ? screen.visibleFrame : NSMakeRect(0, 0, 1440, 900);

    if (self.hasMiniPos) {
        NSPoint pt = NSMakePoint(self.miniLeft, self.miniTop);
        // 校验记忆坐标是否落在任一可用显示器工作区内
        for (NSScreen *sc in [NSScreen screens]) {
            NSRect sf = sc.visibleFrame;
            if (pt.x + kMiniWidth > sf.origin.x + 24 && pt.x < NSMaxX(sf) - 24 &&
                pt.y + kMiniHeight > sf.origin.y + 24 && pt.y < NSMaxY(sf) - 24) {
                return pt;
            }
        }
    }
    // 首次默认停靠在主屏右下工作区
    return NSMakePoint(NSMaxX(vf) - kMiniWidth - 20.0, vf.origin.y + 24.0);
}

- (void)setupMiniWindow {
    NSPoint origin = [self resolveMiniOrigin];
    NSRect frame = NSMakeRect(origin.x, origin.y, kMiniWidth, kMiniHeight);
    NSWindowStyleMask mask = NSWindowStyleMaskBorderless | NSWindowStyleMaskNonactivatingPanel;
    self.miniWindow = [[GeZiMiniPanel alloc] initWithContentRect:frame
                                                       styleMask:mask
                                                         backing:NSBackingStoreBuffered
                                                           defer:NO];
    self.miniWindow.level = NSFloatingWindowLevel;
    self.miniWindow.hidesOnDeactivate = NO;
    self.miniWindow.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces |
                                         NSWindowCollectionBehaviorFullScreenAuxiliary;
    self.miniWindow.opaque = NO;
    self.miniWindow.backgroundColor = [NSColor clearColor];
    self.miniWindow.hasShadow = YES;
    self.miniWindow.releasedWhenClosed = NO;
    self.miniWindow.delegate = self;

    NSView *container = self.miniWindow.contentView;
    container.wantsLayer = YES;
    container.layer.cornerRadius = 12.0;
    container.layer.masksToBounds = YES;

    WKWebViewConfiguration *cfg = [self makeWebViewConfig];
    self.miniWebView = [[WKWebView alloc] initWithFrame:container.bounds configuration:cfg];
    self.miniWebView.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
    self.miniWebView.navigationDelegate = self;
    self.miniWebView.UIDelegate = self;
    [self.miniWebView setValue:@NO forKey:@"drawsBackground"];
    [container addSubview:self.miniWebView];

    NSURL *u = [NSURL URLWithString:self.miniURL];
    if (u) {
        [self.miniWebView loadRequest:[NSURLRequest requestWithURL:u]];
    }
}

- (void)toggleMiniWindow {
    if (!self.miniWindow) return;
    if (self.miniWindow.isVisible) {
        [self hideMiniWindow];
    } else {
        NSPoint origin = [self resolveMiniOrigin];
        [self.miniWindow setFrameOrigin:origin];
        [self.miniWindow orderFrontRegardless];
    }
}

- (void)hideMiniWindow {
    if (!self.miniWindow) return;
    NSRect f = self.miniWindow.frame;
    self.hasMiniPos = YES;
    self.miniLeft = f.origin.x;
    self.miniTop = f.origin.y;
    goDesktopSaveMiniPos((double)f.origin.x, (double)f.origin.y);
    [self.miniWindow orderOut:nil];
}

#pragma mark - 后台静默轻通知（仅主窗口隐藏时右下角无焦点弹出，6秒淡出）

- (void)setupToastPanel {
    NSRect frame = NSMakeRect(0, 0, 326.0, 78.0);
    self.toastPanel = [[GeZiToastPanel alloc] initWithContentRect:frame
                                                        styleMask:(NSWindowStyleMaskBorderless | NSWindowStyleMaskNonactivatingPanel)
                                                          backing:NSBackingStoreBuffered
                                                            defer:NO];
    self.toastPanel.level = NSFloatingWindowLevel;
    self.toastPanel.hidesOnDeactivate = NO;
    self.toastPanel.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces |
                                         NSWindowCollectionBehaviorFullScreenAuxiliary;
    self.toastPanel.opaque = NO;
    self.toastPanel.backgroundColor = [NSColor clearColor];
    self.toastPanel.hasShadow = YES;
    self.toastPanel.releasedWhenClosed = NO;

    GeZiToastView *root = [[GeZiToastView alloc] initWithFrame:frame];
    root.wantsLayer = YES;
    root.layer.cornerRadius = 12.0;
    root.layer.masksToBounds = YES;
    root.layer.borderWidth = 1.0;
    root.layer.borderColor = [[NSColor separatorColor] CGColor];

    NSVisualEffectView *bg = [[NSVisualEffectView alloc] initWithFrame:root.bounds];
    bg.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
    bg.material = NSVisualEffectMaterialPopover;
    bg.blendingMode = NSVisualEffectBlendingModeBehindWindow;
    bg.state = NSVisualEffectStateActive;
    [root addSubview:bg];

    self.toastTitleLabel = [NSTextField labelWithString:@"鸽子下载"];
    self.toastTitleLabel.frame = NSMakeRect(16, 46, 274, 20);
    self.toastTitleLabel.font = [NSFont systemFontOfSize:13.0 weight:NSFontWeightSemibold];
    self.toastTitleLabel.textColor = [NSColor labelColor];
    self.toastTitleLabel.lineBreakMode = NSLineBreakByTruncatingTail;
    [root addSubview:self.toastTitleLabel];

    self.toastBodyLabel = [NSTextField wrappingLabelWithString:@""];
    self.toastBodyLabel.frame = NSMakeRect(16, 12, 292, 32);
    self.toastBodyLabel.font = [NSFont systemFontOfSize:12.0 weight:NSFontWeightRegular];
    self.toastBodyLabel.textColor = [NSColor secondaryLabelColor];
    self.toastBodyLabel.maximumNumberOfLines = 2;
    self.toastBodyLabel.lineBreakMode = NSLineBreakByTruncatingTail;
    [root addSubview:self.toastBodyLabel];

    NSButton *closeBtn = [[NSButton alloc] initWithFrame:NSMakeRect(296, 48, 20, 20)];
    closeBtn.bordered = NO;
    closeBtn.title = @"×";
    closeBtn.font = [NSFont systemFontOfSize:14.0 weight:NSFontWeightMedium];
    closeBtn.target = self;
    closeBtn.action = @selector(hideToastNow);
    [root addSubview:closeBtn];

    __weak typeof(self) weakSelf = self;
    root.onHoverChanged = ^(BOOL hovering) {
        GeZiAppDelegate *strongSelf = weakSelf;
        if (!strongSelf) return;
        if (hovering) {
            if (strongSelf.toastTimer) {
                [strongSelf.toastTimer invalidate];
                strongSelf.toastTimer = nil;
            }
        } else {
            [strongSelf scheduleToastHideAfter:2.0];
        }
    };
    root.onClicked = ^{
        GeZiAppDelegate *strongSelf = weakSelf;
        if (!strongSelf) return;
        [strongSelf hideToastNow];
        [strongSelf showMainWindow];
    };

    self.toastPanel.contentView = root;
}

- (BOOL)isMainWindowHidden {
    if (!self.mainWindow) return YES;
    return (!self.mainWindow.isVisible) || self.mainWindow.isMiniaturized;
}

- (void)showToastIfHiddenWithTitle:(NSString *)title body:(NSString *)body {
    if (![self isMainWindowHidden]) return;
    if (!self.toastPanel) return;

    self.toastTitleLabel.stringValue = title.length > 0 ? title : @"鸽子下载";
    self.toastBodyLabel.stringValue = body ?: @"";

    NSScreen *screen = [NSScreen mainScreen] ?: [[NSScreen screens] firstObject];
    NSRect vf = screen ? screen.visibleFrame : NSMakeRect(0, 0, 1440, 900);
    CGFloat x = NSMaxX(vf) - self.toastPanel.frame.size.width - 18.0;
    CGFloat y = vf.origin.y + 20.0;
    if (self.miniWindow && self.miniWindow.isVisible) {
        NSRect mf = self.miniWindow.frame;
        if (mf.origin.y < y + 90.0 && mf.origin.x > x - 120.0) {
            y = NSMaxY(mf) + 12.0;
        }
    }
    [self.toastPanel setFrameOrigin:NSMakePoint(x, y)];
    self.toastPanel.alphaValue = 0.0;
    [self.toastPanel orderFrontRegardless];

    [NSAnimationContext runAnimationGroup:^(NSAnimationContext *ctx) {
        ctx.duration = 0.22;
        self.toastPanel.animator.alphaValue = 1.0;
    }];

    [self scheduleToastHideAfter:6.0];
}

- (void)scheduleToastHideAfter:(NSTimeInterval)seconds {
    if (self.toastTimer) {
        [self.toastTimer invalidate];
        self.toastTimer = nil;
    }
    self.toastTimer = [NSTimer scheduledTimerWithTimeInterval:seconds
                                                       target:self
                                                     selector:@selector(fadeOutToast)
                                                     userInfo:nil
                                                      repeats:NO];
}

- (void)fadeOutToast {
    self.toastTimer = nil;
    if (!self.toastPanel || !self.toastPanel.isVisible) return;
    [NSAnimationContext runAnimationGroup:^(NSAnimationContext *ctx) {
        ctx.duration = 0.24;
        self.toastPanel.animator.alphaValue = 0.0;
    } completionHandler:^{
        if (self.toastPanel.alphaValue <= 0.05) {
            [self.toastPanel orderOut:nil];
        }
    }];
}

- (void)hideToastNow {
    if (self.toastTimer) {
        [self.toastTimer invalidate];
        self.toastTimer = nil;
    }
    if (self.toastPanel && self.toastPanel.isVisible) {
        [self.toastPanel orderOut:nil];
    }
}

#pragma mark - 剪贴板轮询监听（仅检测 changeCount 增量，绝不阻塞主线程）

- (void)startClipboardWatcher {
    self.lastPasteboardCount = [NSPasteboard generalPasteboard].changeCount;
    self.clipboardTimer = [NSTimer scheduledTimerWithTimeInterval:0.5
                                                           target:self
                                                         selector:@selector(pollPasteboard:)
                                                         userInfo:nil
                                                          repeats:YES];
}

- (void)pollPasteboard:(NSTimer *)timer {
    NSPasteboard *pb = [NSPasteboard generalPasteboard];
    NSInteger cc = pb.changeCount;
    if (cc == self.lastPasteboardCount) return;
    self.lastPasteboardCount = cc;

    NSString *str = [pb stringForType:NSPasteboardTypeString];
    if (str.length == 0) return;
    const char *utf8 = str.UTF8String;
    if (!utf8 || strlen(utf8) > 20000) return;
    goDesktopOnClipboardText((char *)utf8);
}

#pragma mark - WKScriptMessageHandler（JS <-> Cocoa 原生窗口动作桥接）

- (void)userContentController:(WKUserContentController *)userContentController
      didReceiveScriptMessage:(WKScriptMessage *)message {
    if (![message.name isEqualToString:@"geziDesktop"]) return;
    NSDictionary *body = [message.body isKindOfClass:[NSDictionary class]] ? (NSDictionary *)message.body : nil;
    NSString *action = [body[@"action"] isKindOfClass:[NSString class]] ? body[@"action"] : @"";

    if ([action isEqualToString:@"minimize"]) {
        [self.mainWindow miniaturize:nil];
    } else if ([action isEqualToString:@"maximize"]) {
        [self.mainWindow zoom:nil];
    } else if ([action isEqualToString:@"close"]) {
        [self handleMainCloseRequest];
    } else if ([action isEqualToString:@"drag-main"]) {
        NSEvent *ev = [NSApp currentEvent];
        if (ev) [self.mainWindow performWindowDragWithEvent:ev];
    } else if ([action isEqualToString:@"drag-mini"]) {
        NSEvent *ev = [NSApp currentEvent];
        if (ev) [self.miniWindow performWindowDragWithEvent:ev];
    } else if ([action isEqualToString:@"hide-mini"]) {
        [self hideMiniWindow];
    } else if ([action isEqualToString:@"open-main"]) {
        [self showMainWindow];
    }
}

#pragma mark - WKNavigationDelegate & WKUIDelegate（外部链接转浏览器 + 原生弹窗 + 文件选择）

- (BOOL)isLocalhostURL:(NSURL *)url {
    if (!url) return YES;
    NSString *scheme = url.scheme.lowercaseString;
    if ([scheme isEqualToString:@"about"] || [scheme isEqualToString:@"data"] || [scheme isEqualToString:@"blob"]) {
        return YES;
    }
    NSString *host = url.host.lowercaseString;
    return [host isEqualToString:@"127.0.0.1"] || [host isEqualToString:@"localhost"] || [host isEqualToString:@"::1"];
}

- (void)webView:(WKWebView *)webView
decidePolicyForNavigationAction:(WKNavigationAction *)navigationAction
decisionHandler:(void (^)(WKNavigationActionPolicy))decisionHandler {
    NSURL *url = navigationAction.request.URL;
    if (url && ![self isLocalhostURL:url]) {
        if ([url.scheme.lowercaseString isEqualToString:@"http"] ||
            [url.scheme.lowercaseString isEqualToString:@"https"]) {
            [[NSWorkspace sharedWorkspace] openURL:url];
        }
        decisionHandler(WKNavigationActionPolicyCancel);
        return;
    }
    decisionHandler(WKNavigationActionPolicyAllow);
}

- (WKWebView *)webView:(WKWebView *)webView
createWebViewWithConfiguration:(WKWebViewConfiguration *)configuration
   forNavigationAction:(WKNavigationAction *)navigationAction
        windowFeatures:(WKWindowFeatures *)windowFeatures {
    NSURL *url = navigationAction.request.URL;
    if (url && ([url.scheme.lowercaseString isEqualToString:@"http"] ||
                [url.scheme.lowercaseString isEqualToString:@"https"])) {
        [[NSWorkspace sharedWorkspace] openURL:url];
    }
    return nil;
}

- (void)webView:(WKWebView *)webView
runJavaScriptAlertPanelWithMessage:(NSString *)message
initiatedByFrame:(WKFrameInfo *)frame
completionHandler:(void (^)(void))completionHandler {
    NSAlert *alert = [[NSAlert alloc] init];
    alert.messageText = @"提示";
    alert.informativeText = message ?: @"";
    [alert addButtonWithTitle:@"确定"];
    [alert runModal];
    completionHandler();
}

- (void)webView:(WKWebView *)webView
runJavaScriptConfirmPanelWithMessage:(NSString *)message
initiatedByFrame:(WKFrameInfo *)frame
completionHandler:(void (^)(BOOL))completionHandler {
    NSAlert *alert = [[NSAlert alloc] init];
    alert.messageText = @"确认操作";
    alert.informativeText = message ?: @"";
    [alert addButtonWithTitle:@"确定"];
    [alert addButtonWithTitle:@"取消"];
    completionHandler([alert runModal] == NSAlertFirstButtonReturn);
}

- (void)webView:(WKWebView *)webView
runJavaScriptTextInputPanelWithPrompt:(NSString *)prompt
    defaultText:(NSString *)defaultText
initiatedByFrame:(WKFrameInfo *)frame
completionHandler:(void (^)(NSString * _Nullable))completionHandler {
    NSAlert *alert = [[NSAlert alloc] init];
    alert.messageText = prompt ?: @"请输入";
    [alert addButtonWithTitle:@"确定"];
    [alert addButtonWithTitle:@"取消"];
    NSTextField *input = [[NSTextField alloc] initWithFrame:NSMakeRect(0, 0, 280, 24)];
    input.stringValue = defaultText ?: @"";
    alert.accessoryView = input;
    [alert.window setInitialFirstResponder:input];
    if ([alert runModal] == NSAlertFirstButtonReturn) {
        completionHandler(input.stringValue);
    } else {
        completionHandler(nil);
    }
}

- (void)webView:(WKWebView *)webView
runOpenPanelWithParameters:(WKOpenPanelParameters *)parameters
initiatedByFrame:(WKFrameInfo *)frame
completionHandler:(void (^)(NSArray<NSURL *> * _Nullable))completionHandler {
    NSOpenPanel *panel = [NSOpenPanel openPanel];
    panel.canChooseFiles = YES;
    panel.canChooseDirectories = NO;
    panel.allowsMultipleSelection = parameters.allowsMultipleSelection;
    [panel beginWithCompletionHandler:^(NSModalResponse result) {
        if (result == NSModalResponseOK) {
            completionHandler(panel.URLs);
        } else {
            completionHandler(nil);
        }
    }];
}

@end

#pragma mark - C 桥接入口函数（供 Go 调用）

void gezi_darwin_run(const char *mainURL, const char *miniURL, const char *webURL, int hasMiniPos, double miniLeft, double miniTop) {
    @autoreleasepool {
        NSApplication *app = [NSApplication sharedApplication];
        [app setActivationPolicy:NSApplicationActivationPolicyRegular];

        gDelegate = [[GeZiAppDelegate alloc] init];
        gDelegate.mainURL = mainURL ? [NSString stringWithUTF8String:mainURL] : @"";
        gDelegate.miniURL = miniURL ? [NSString stringWithUTF8String:miniURL] : @"";
        gDelegate.webURL  = webURL  ? [NSString stringWithUTF8String:webURL]  : @"";
        gDelegate.hasMiniPos = (hasMiniPos != 0);
        gDelegate.miniLeft = (CGFloat)miniLeft;
        gDelegate.miniTop  = (CGFloat)miniTop;

        [app setDelegate:gDelegate];
        [app run];
    }
}

void gezi_darwin_show_main(void) {
    dispatch_async(dispatch_get_main_queue(), ^{
        if (gDelegate) {
            [gDelegate showMainWindow];
        }
    });
}

void gezi_darwin_notify_if_hidden(const char *title, const char *body) {
    NSString *nsTitle = title ? [NSString stringWithUTF8String:title] : @"鸽子下载";
    NSString *nsBody  = body  ? [NSString stringWithUTF8String:body]  : @"";
    dispatch_async(dispatch_get_main_queue(), ^{
        if (gDelegate) {
            [gDelegate showToastIfHiddenWithTitle:nsTitle body:nsBody];
        }
    });
}

void gezi_darwin_refresh_tray(void) {
    // 菜单栏右键菜单每次按需实时拉取最新状态，此处预留给后续动态徽标扩展
}

void gezi_darwin_quit(void) {
    dispatch_async(dispatch_get_main_queue(), ^{
        if (gDelegate) {
            [gDelegate performFinalQuit];
        }
    });
}
