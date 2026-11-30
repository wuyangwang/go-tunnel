package main

import (
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"gotunnel/internal/client"
)

// TestLayoutSnapshot renders the view in MyGo's headless tester, writes the
// frame as a PNG and checks the key boxes so layout regressions are caught
// without a visible window.
func TestLayoutSnapshot(t *testing.T) {
	a.settingsOpen = false
	a.apps = []client.AppInfo{{IP: "192.168.1.23", Pending: 2, Waiting: 3}}
	tt := ui.NewTester(a.view, 540, 640)

	for _, label := range []string{"GoTunnel", "连接", "编辑", "App 列表", "192.168.1.23 · 等待 3s · 排队 2", "同意", "日志", "清空"} {
		r, ok := tt.Find(label)
		if !ok {
			t.Errorf("element %q not found", label)
			continue
		}
		t.Logf("%-28s x=%6.1f y=%6.1f w=%6.1f h=%6.1f", label, r.X, r.Y, r.W, r.H)
	}

	button, ok := tt.Find("连接")
	if !ok {
		t.Fatal("connect button not found")
	}
	if center := button.X + button.W/2; center < 250 || center > 290 {
		t.Errorf("connect button center x=%.1f, want ~270", center)
	}
	clear, ok := tt.Find("清空")
	if !ok {
		t.Fatal("log clear button not found")
	}
	if clear.Y < 0 || clear.Y+clear.H > 640 || clear.Y > 400 {
		t.Errorf("log panel is too low or outside the window: y=%.1f h=%.1f", clear.Y, clear.H)
	}
	if err := tt.Click("编辑"); err != nil {
		t.Fatal(err)
	}
	if !tt.HasText("设置") {
		t.Error("edit link did not open the settings modal")
	}
	var hostBox, portBox ui.Rect
	labelBox, ok := tt.Find("服务器")
	if !ok {
		t.Fatal("server label not found")
	}
	t.Logf("label %-16s x=%6.1f y=%6.1f w=%6.1f h=%6.1f", "服务器", labelBox.X, labelBox.Y, labelBox.W, labelBox.H)
	for _, label := range []string{"服务器 IP 输入框", "服务器端口"} {
		r, ok := tt.Find(label)
		if !ok {
			t.Errorf("field %q not found", label)
			continue
		}
		t.Logf("field %-16s x=%6.1f y=%6.1f w=%6.1f h=%6.1f", label, r.X, r.Y, r.W, r.H)
		if label == "服务器 IP 输入框" {
			hostBox = r
		} else {
			portBox = r
		}
	}
	if hostBox.Y != portBox.Y || hostBox.H != portBox.H {
		t.Errorf("server host/port inputs not aligned: y=%v/%.1f h=%v/%.1f", hostBox.Y, portBox.Y, hostBox.H, portBox.H)
	}
	labelCenter := labelBox.Y + labelBox.H/2
	inputCenter := hostBox.Y + hostBox.H/2
	delta := labelCenter - inputCenter
	if delta < 0 {
		delta = -delta
	}
	if delta > 1 {
		t.Errorf("label/input not vertically centered: label=%.1f input=%.1f", labelCenter, inputCenter)
	}

	path := filepath.Join(t.TempDir(), "layout.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatal(err)
	}
	t.Logf("snapshot: %s", path)
}
