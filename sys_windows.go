package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
)

const noWindow = 0x08000000

func hide(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: noWindow}
}

func killTree(c *exec.Cmd) {
	if c.Process == nil {
		return
	}
	k := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid))
	hide(k)
	if k.Run() != nil {
		c.Process.Kill()
	}
}

func openFolder(dir, file string) {
	c := exec.Command("explorer.exe")
	line := `explorer.exe "` + dir + `"`
	if file != "" {
		if _, err := os.Stat(file); err == nil {
			line = `explorer.exe /select,"` + file + `"`
		}
	}
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	c.Start()
}

func chooseDir() string {
	script := `[Console]::OutputEncoding=[Text.Encoding]::UTF8; Add-Type -AssemblyName System.Windows.Forms; ` +
		`$o=New-Object Windows.Forms.Form -Property @{TopMost=$true}; $d=New-Object Windows.Forms.FolderBrowserDialog; ` +
		`if($d.ShowDialog($o) -eq 'OK'){$d.SelectedPath}`
	c := exec.Command("powershell", "-NoProfile", "-STA", "-Command", script)
	hide(c)
	out, _ := c.Output()
	return strings.TrimSpace(strings.TrimPrefix(string(out), "\ufeff"))
}

func messageBox(text string) {
	t, _ := syscall.UTF16PtrFromString(text)
	n, _ := syscall.UTF16PtrFromString("FVDM")
	syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(n)), 0x40)
}

func fatal(msg string) {
	messageBox(msg)
	os.Exit(1)
}

func runWindow(url, data string, a *App) {
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		DataPath:      data,
		AutoFocus:     true,
		WindowOptions: webview2.WindowOptions{Title: "FVDM", Width: 1100, Height: 760, IconId: 2, Center: true},
	})
	if w == nil {
		// No WebView2 runtime: use the default browser instead.
		exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
		lastPing.Store(time.Now().Unix())
		for !a.wantsRestart() && (a.busy() || time.Now().Unix()-lastPing.Load() < 180) {
			time.Sleep(5 * time.Second)
		}
		return
	}
	defer w.Destroy()
	a.mu.Lock()
	a.quit = func() { w.Dispatch(w.Terminate) }
	a.mu.Unlock()
	w.SetSize(820, 600, webview2.HintMin)
	w.Navigate(url)
	w.Run()
}
