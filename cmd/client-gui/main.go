// gotunnel-client-gui: Windows GUI client backed by MyGo Native UI.
package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	_ "gotunnel/cmd/client-gui/locales"
	"gotunnel/internal/client"
	"gotunnel/internal/clientcfg"
	"gotunnel/internal/guilog"
	"gotunnel/internal/version"
)

//go:embed resources/icon.png
var appIcon []byte

const (
	logLimit       = 500
	redrawInterval = 100 * time.Millisecond
	instanceAddr   = "127.0.0.1:45789"
)

type guiConfig struct {
	ServerHost  string `json:"server_host"`
	ServerPort  string `json:"server_port"`
	CharlesPort string `json:"charles_port"`
	Token       string `json:"token"`
	Name        string `json:"name"`
}

func defaultConfig() guiConfig {
	return guiConfig{
		ServerHost:  "",
		ServerPort:  "4567",
		CharlesPort: "8890",
		Name:        randomName(),
	}
}

func randomName() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "client-gui"
	}
	return "client-" + hex.EncodeToString(b)
}

func configPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", "client-gui.json")
	}
	return filepath.Join(home, ".gotunnel", "client-gui.json")
}

func loadConfig() guiConfig {
	cfg := defaultConfig()
	b, err := os.ReadFile(configPath())
	if err != nil {
		return cfg
	}
	var saved guiConfig
	if err := json.Unmarshal(b, &saved); err != nil {
		return cfg
	}
	if saved.ServerHost != "" {
		cfg.ServerHost = saved.ServerHost
	}
	if saved.ServerPort != "" {
		cfg.ServerPort = saved.ServerPort
	}
	if saved.CharlesPort != "" {
		cfg.CharlesPort = saved.CharlesPort
	}
	cfg.Token = saved.Token
	if saved.Name != "" {
		cfg.Name = saved.Name
	}
	return cfg
}

func (c guiConfig) save() {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	path := configPath()
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	_ = os.WriteFile(path, b, 0o600)
}

type app struct {
	win      *mygo.Window
	tray     *mygo.Tray
	cfg      guiConfig
	buf      *guilog.Buffer
	log      *slog.Logger
	commands chan client.Command

	mu          sync.Mutex
	cancel      context.CancelFunc
	runID       uint64
	charlesAddr string
	quitting    bool

	settingsOpen bool
	state        client.State
	apps         []client.AppInfo
	lines        []string
	charlesUp    bool
	toast        string
	connectedAt  time.Time
	scroll       ui.ScrollState
}

// applyTheme keeps the system's light/dark background but gives the app
// a calm blue accent so the main circular button stands out.
func applyTheme(c *ui.Context) {
	base := ui.LightTheme()
	if c.Theme().Dark {
		base = ui.DarkTheme()
	}
	theme := *base
	theme.Accent = ui.RGB(29, 78, 216) // #1D4ED8
	theme.AccentHover = ui.RGB(30, 64, 175)
	theme.AccentPressed = ui.RGB(30, 64, 175)
	theme.AccentText = ui.RGB(255, 255, 255)
	if theme.Dark {
		theme.Accent = ui.RGB(59, 130, 246) // #3B82F6
		theme.AccentHover = ui.RGB(96, 165, 250)
	}
	theme.Radius = 6
	theme.Spacing = 4
	c.SetTheme(&theme)
}

func (a *app) view(c *ui.Context) {
	applyTheme(c)
	theme := c.Theme()

	label, status := "连接", "未连接"
	switch a.state {
	case client.StateConnecting:
		label, status = "连接中", "连接中"
	case client.StateConnected:
		d := c.Now().Sub(a.connectedAt)
		if d < 0 {
			d = 0
		}
		label, status = fmt.Sprintf("%02d:%02d", int(d.Minutes()), int(d.Seconds())%60), "已连接"
		c.After(time.Second)
	case client.StateAuthError:
		label, status = "认证失败", "认证失败"
	}

	const contentWidth = 540 - 2*16
	ui.Column(c).Fill().Padding(16).Gap(8).Children(func() {
		ui.Row(c).Gap(8).Children(func() {
			ui.Text(c, "GoTunnel").FontSize(18).Bold()
			ui.Badge(c, status)
			ui.Spacer(c)
			ui.Row(c).Gap(12).Children(func() {
				edit := ui.ButtonBase(c).Padding(4, 8)
				editColor := theme.Accent
				if edit.Hovered() {
					editColor = theme.AccentHover
				}
				if edit.Children(func() {
					ui.Text(c, "编辑").TextColor(editColor)
				}).Clicked() {
					a.settingsOpen = true
				}
				if a.charlesUp {
					ui.Text(c, "Charles已启动").TextColor(theme.TextMuted)
				} else {
					start := ui.ButtonBase(c).Padding(4, 8)
					startColor := theme.Accent
					if start.Hovered() {
						startColor = theme.AccentHover
					}
					if start.Children(func() {
						ui.Text(c, "启动 Charles").TextColor(startColor)
					}).Clicked() {
						a.startCharles()
					}
				}
				if a.state == client.StateConnected && ui.ButtonBase(c).Padding(4, 8).Children(func() {
					ui.Text(c, "断开").TextColor(theme.Accent)
				}).Clicked() {
					a.toggle()
				}
			})
		})

		ui.Column(c).Width(contentWidth).Center().Gap(6).Height(150).Children(func() {
			if ui.PrimaryButton(c, label).Size(116, 116).Radius(58).FontSize(19).
				Disabled(a.state == client.StateConnecting).Clicked() {
				a.toggle()
			}
			ui.Text(c, a.cfg.Name).TextColor(theme.TextMuted).FontSize(12)
		})

		ui.Box(c).Width(contentWidth).Gap(8).Padding(8).Background(theme.Surface).
			Border(1, theme.Border).Radius(10).Children(func() {
			var pending, connected []client.AppInfo
			for _, info := range a.apps {
				if info.BoundTo != "" {
					connected = append(connected, info)
				} else if info.Pending > 0 {
					pending = append(pending, info)
				}
			}
			ui.Row(c).Children(func() {
				ui.Text(c, "App 列表").Bold()
				ui.Text(c, fmt.Sprintf("待批准 %d · 已连接 %d", len(pending), len(connected))).TextColor(theme.TextMuted).Grow(1)
			})
			ui.Scroll(c).Height(96).Children(func() {
				if len(pending) == 0 && len(connected) == 0 {
					ui.Text(c, "暂无待批准的手机").TextColor(theme.TextMuted)
				}
				if len(pending) > 0 {
					ui.Text(c, "待批准").TextColor(theme.TextMuted).FontSize(11)
					for _, info := range pending {
						entry := info
						ui.Row(c.Key("pending-"+entry.IP)).Gap(8).Padding(0, 8, 0, 0).Children(func() {
							ui.Text(c, fmt.Sprintf("%s · 等待 %ds · 排队 %d", entry.IP, entry.Waiting, entry.Pending)).Grow(1)
							if ui.Button(c, "同意").Clicked() {
								a.send(client.CommandApprove, entry.IP)
							}
						})
					}
				}
				if len(connected) > 0 {
					ui.Text(c, "已连接").TextColor(theme.TextMuted).FontSize(11)
					for _, info := range connected {
						entry := info
						ui.Row(c.Key("connected-"+entry.IP)).Gap(8).Padding(0, 8, 0, 0).Children(func() {
							ui.Text(c, entry.IP).Grow(1)
							ui.Text(c, "→ "+entry.BoundTo)
							if ui.Button(c, "释放").Clicked() {
								a.send(client.CommandRelease, entry.IP)
							}
						})
					}
				}
			})
		})

		ui.Box(c).Fill().Grow(1).Gap(8).Padding(12).Background(theme.Surface).
			Border(1, theme.Border).Radius(10).Children(func() {
			ui.Row(c).Children(func() {
				ui.Text(c, "日志").Bold()
				ui.Text(c, fmt.Sprintf("%d 条", len(a.lines))).TextColor(theme.TextMuted).Grow(1)
				if ui.Button(c, "清空").Clicked() {
					a.buf.Clear()
					a.lines = nil
				}
			})
			if a.scroll.Y >= a.scroll.MaxY {
				a.scroll.Y = math.MaxFloat32
			}
			ui.Scroll(c).TrackScroll(&a.scroll).Grow(1).Children(func() {
				for i, line := range a.lines {
					ui.Text(c.Key(i), line).Font("monospace").FontSize(12)
				}
			})
		})

		ui.Modal(c, &a.settingsOpen, func() {
			ui.Row(c).Gap(8).Children(func() {
				ui.Text(c, "设置").Bold()
				ui.Text(c, "版本 "+version.Version).TextColor(theme.TextMuted).Grow(1)
			})
			hostErr, serverPortErr, charlesErr, tokenErr := a.validateFields()
			// All inputs are exactly 32 high and share one row height, so
			// labels and inputs line up. Validation is shown as one line
			// below the form instead of inside the rows.
			ui.Box(c).Gap(10).Padding(14).Background(theme.Surface).
				Border(1, theme.Border).Radius(10).Children(func() {
				ui.Row(c).Gap(8).Children(func() {
					ui.Text(c, "服务器").Width(110)
					ui.Row(c).Grow(1).Height(32).Children(func() {
						ui.TextInput(c, &a.cfg.ServerHost).Grow(1).Height(32).Label("服务器 IP 输入框")
					})
					ui.TextInput(c, &a.cfg.ServerPort).Width(70).Height(32).Label("服务器端口")
				})
				ui.Row(c).Gap(8).Children(func() {
					ui.Text(c, "Charles 代理端口").Width(110)
					ui.TextInput(c, &a.cfg.CharlesPort).Width(90).Height(32).Label("Charles 代理端口值")
					if a.charlesUp {
						ui.Badge(c, "就绪")
					} else {
						ui.Text(c, "未启动").TextColor(theme.TextMuted)
					}
				})
				ui.Row(c).Gap(8).Children(func() {
					ui.Text(c, "Token").Width(110)
					ui.Row(c).Grow(1).Height(32).Children(func() {
						ui.TextInput(c, &a.cfg.Token).Grow(1).Height(32).Label("Token 输入框")
					})
				})
			})
			var errs []string
			if hostErr != "" {
				errs = append(errs, "服务器 IP "+hostErr)
			}
			if serverPortErr != "" {
				errs = append(errs, "服务器端口 "+serverPortErr)
			}
			if charlesErr != "" {
				errs = append(errs, "Charles 代理端口 "+charlesErr)
			}
			if tokenErr != "" {
				errs = append(errs, "Token "+tokenErr)
			}
			if len(errs) > 0 {
				ui.Text(c, strings.Join(errs, "；")).TextColor(theme.Danger).FontSize(12)
			}
			ui.Row(c).Gap(8).Fill().Justify(ui.End).Children(func() {
				if ui.Button(c, "取消").Clicked() {
					a.settingsOpen = false
				}
				if ui.PrimaryButton(c, "保存").Clicked() {
					a.cfg.save()
					a.settingsOpen = false
				}
			})
		})

		if a.toast != "" {
			c.Toast(a.toast)
			a.toast = ""
		}
	})
}
func (a *app) setState(s client.State) {
	if a.win == nil {
		return
	}
	a.win.Update(func() {
		a.state = s
		if s == client.StateConnected {
			a.connectedAt = time.Now()
		}
	})
}

func (a *app) toggle() {
	a.mu.Lock()
	cancel := a.cancel
	a.cancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
		return
	}
	a.connect()
}

func (a *app) validateFields() (hostErr, serverPortErr, charlesErr, tokenErr string) {
	if a.cfg.ServerHost == "" {
		hostErr = "不能为空"
	}
	if !validPort(a.cfg.ServerPort) {
		serverPortErr = "1-65535"
	}
	if !validPort(a.cfg.CharlesPort) {
		charlesErr = "1-65535"
	}
	if a.cfg.Token == "" {
		tokenErr = "不能为空"
	}
	return
}

func (a *app) connect() {
	cfg := a.cfg
	if hostErr, serverPortErr, charlesErr, tokenErr := a.validateFields(); hostErr != "" ||
		serverPortErr != "" || charlesErr != "" || tokenErr != "" {
		a.showToast("请填写：服务器IP、服务器端口、Charles代理端口、Token")
		return
	}
	addr := net.JoinHostPort(cfg.ServerHost, cfg.ServerPort)
	local := net.JoinHostPort("127.0.0.1", cfg.CharlesPort)

	tlsConfig, err := clientcfg.LoadTLSConfig(cfg.Token, "")
	if err != nil {
		a.showToast("TLS 配置失败: " + err.Error())
		return
	}
	cfg.save()

	ctx, cancel := context.WithCancel(context.Background())
	a.mu.Lock()
	a.runID++
	id := a.runID
	a.cancel = cancel
	a.charlesAddr = local
	a.mu.Unlock()

	opts := client.Options{
		ServerAddr:    addr,
		LocalAddr:     local,
		TLSConfig:     tlsConfig,
		Token:         cfg.Token,
		Name:          cfg.Name,
		ManualApprove: true,
		Commands:      a.commands,
		OnState:       a.setState,
		OnApps: func(apps []client.AppInfo) {
			if a.win != nil {
				a.win.Update(func() { a.apps = apps })
			}
		},
		Logger: a.log,
	}
	go func() {
		if err := client.Run(ctx, opts); err != nil {
			a.showToast("连接失败：" + err.Error())
		}
		a.mu.Lock()
		if a.runID == id {
			a.cancel = nil
		}
		a.mu.Unlock()
	}()
}

func validPort(s string) bool {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return err == nil && n >= 1 && n <= 65535
}

func (a *app) send(kind, id string) {
	select {
	case a.commands <- client.Command{Kind: kind, ID: id}:
	default:
	}
}

func (a *app) showToast(msg string) {
	if a.win == nil {
		return
	}
	a.win.Update(func() { a.toast = msg })
}

func (a *app) startCharles() {
	for _, path := range []string{
		`C:\Program Files\Charles\Charles.exe`,
		`C:\Program Files (x86)\Charles\Charles.exe`,
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Charles", "Charles.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Charles", "Charles.exe"),
	} {
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			if err := exec.Command(path).Start(); err != nil {
				a.showToast("启动 Charles 失败: " + err.Error())
			} else {
				a.showToast("已启动 Charles")
			}
			return
		}
	}
	a.showToast("未找到 Charles.exe")
}

func probeCharles(addr string) bool {
	if addr == "" {
		return false
	}
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (a *app) monitorCharles(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	check := func() {
		a.mu.Lock()
		addr := a.charlesAddr
		a.mu.Unlock()
		if addr == "" {
			return
		}
		up := probeCharles(addr)
		if a.win != nil {
			a.win.Update(func() { a.charlesUp = up })
		}
	}
	check()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

func (a *app) refreshLogs(ctx context.Context) {
	ticker := time.NewTicker(redrawInterval)
	defer ticker.Stop()
	var last uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			v := a.buf.Version()
			if v == last || a.win == nil {
				continue
			}
			last = v
			lines := a.buf.Snapshot()
			a.win.Update(func() { a.lines = lines })
		}
	}
}

func (a *app) quit() {
	a.quitting = true
	a.mu.Lock()
	cancel := a.cancel
	a.cancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if a.tray != nil {
		a.tray.Destroy()
		a.tray = nil
	}
}

func trayIcon() []byte { return appIcon }

// singleInstance returns true for the first process. A second process
// pokes the listener (which restores the first window) and exits.
func singleInstance() bool {
	ln, err := net.Listen("tcp", instanceAddr)
	if err != nil {
		conn, derr := net.DialTimeout("tcp", instanceAddr, 300*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
		}
		return false
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
			mygo.RunOnMain(func() {
				if a.win != nil {
					a.win.Show()
				}
			})
		}
	}()
	return true
}

var a = &app{
	cfg:      loadConfig(),
	buf:      guilog.New(logLimit),
	commands: make(chan client.Command, 32),
}

func main() {
	a.log = slog.New(a.buf)
	a.charlesAddr = net.JoinHostPort("127.0.0.1", a.cfg.CharlesPort)

	if len(os.Args) > 1 && os.Args[1] == "-version" {
		fmt.Printf("gotunnel-client-gui %s\n", version.Version)
		return
	}
	a.log.Info("gotunnel client gui starting", "version", version.Version)

	if !singleInstance() {
		return
	}

	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:     "GoTunnel",
			Width:     540,
			Height:    640,
			MinWidth:  420,
			MinHeight: 560,
			Content:   ui.View(a.view),
		})
		a.win.OnClose(func(e *mygo.CloseEvent) {
			if !a.quitting {
				e.PreventDefault()
				a.win.Hide()
			}
		})
		tray, err := mygo.NewTray(mygo.TrayOptions{
			Icon:    trayIcon(),
			ToolTip: "GoTunnel",
			// Windows shows this menu on right-click; left-click still
			// reaches OnClick below.
			Menu: mygo.NewMenu([]*mygo.MenuItem{
				{Label: "显示窗口", Click: func(*mygo.MenuItem, *mygo.Window) { a.win.Show() }},
				{Label: "断开 / 连接", Click: func(*mygo.MenuItem, *mygo.Window) { a.toggle() }},
				mygo.Separator(),
				{Label: "退出", Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }},
			}),
		})
		if err != nil {
			a.log.Error("tray init failed", "err", err)
		} else {
			a.tray = tray
			tray.OnClick(func() { a.win.Show() })
		}
		mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { a.quit() })
		mygo.App.OnWindowAllClosed(func() {})

		ctx, cancel := context.WithCancel(context.Background())
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) { cancel() })
		go a.monitorCharles(ctx)
		go a.refreshLogs(ctx)
	})

	if err := mygo.App.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "gotunnel-client-gui:", err)
		os.Exit(1)
	}
}
