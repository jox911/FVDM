package main

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type Setup struct {
	Running bool    `json:"running"`
	Step    string  `json:"step"`
	Percent float64 `json:"percent"`
	Error   string  `json:"error"`
}

func binDir() string {
	d, err := os.UserCacheDir() // %LOCALAPPDATA% on Windows
	if err != nil {
		d = dataDir()
	}
	d = filepath.Join(d, "FVDM", "bin")
	os.MkdirAll(d, 0o755)
	return d
}

// tool returns the full path of a helper program, or "" if it is missing.
func tool(name string) string {
	file := name
	if runtime.GOOS == "windows" {
		file += ".exe"
	}
	p := filepath.Join(binDir(), file)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if p, err := exec.LookPath(file); err == nil && filepath.IsAbs(p) {
		return p
	}
	return ""
}

func toolsReady() bool {
	return tool("yt-dlp") != "" && tool("ffmpeg") != "" && (runtime.GOOS != "windows" || tool("deno") != "")
}

type dep struct {
	name, label, url string
	files            []string // files to pull out of a zip
}

var deps = []dep{
	{"yt-dlp", "محرك التحميل", "https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp.exe", nil},
	{"deno", "مشغّل يوتيوب", "https://github.com/denoland/deno/releases/latest/download/deno-x86_64-pc-windows-msvc.zip", []string{"deno.exe"}},
	{"ffmpeg", "أداة دمج وتحويل الصوت والفيديو", "https://github.com/yt-dlp/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-win64-gpl.zip", []string{"ffmpeg.exe", "ffprobe.exe"}},
}

func (a *App) startSetup() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setup.Running {
		return
	}
	a.setup = Setup{Running: true}
	go func() {
		err := a.runSetup()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.setup = Setup{}
		if err != nil {
			a.setup.Error = "التنزيل فشل: " + err.Error()
		}
	}()
}

func (a *App) runSetup() error {
	if runtime.GOOS != "windows" {
		return errors.New("التنزيل التلقائي لويندوز بس")
	}
	for i, d := range deps {
		if tool(d.name) != "" {
			continue
		}
		a.mu.Lock()
		a.setup.Step = d.label
		a.setup.Percent = 0
		a.mu.Unlock()
		tmp := filepath.Join(binDir(), deps[i].name+".download")
		err := a.fetch(d.url, tmp, func(p float64) { a.setup.Percent = p })
		if err == nil {
			if d.files == nil {
				err = os.Rename(tmp, filepath.Join(binDir(), d.name+".exe"))
			} else {
				err = unzip(tmp, binDir(), d.files)
			}
		}
		os.Remove(tmp)
		if err != nil {
			return err
		}
	}
	return nil
}

type counter struct {
	a           *App
	set         func(float64)
	done, total int64
	idle        *time.Timer
}

func (c *counter) Write(p []byte) (int, error) {
	c.idle.Reset(time.Minute)
	c.done += int64(len(p))
	if c.total > 0 {
		c.a.mu.Lock()
		c.set(float64(c.done) * 100 / float64(c.total))
		c.a.mu.Unlock()
	}
	return len(p), nil
}

func (a *App) fetch(url, dst string, set func(float64)) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Give up if no data arrives for a minute.
	idle := time.AfterFunc(time.Minute, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New(res.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.TeeReader(res.Body, &counter{a: a, set: set, total: res.ContentLength, idle: idle}))
	if ctx.Err() != nil {
		err = errors.New("النت وقف أثناء التنزيل، جرّب تاني")
	}
	return errors.Join(err, f.Close())
}

func unzip(src, dir string, want []string) error {
	z, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer z.Close()
	found := 0
	for _, f := range z.File {
		base := path.Base(f.Name)
		for _, w := range want {
			if !strings.EqualFold(base, w) {
				continue
			}
			r, err := f.Open()
			if err != nil {
				return err
			}
			dst := filepath.Join(dir, w)
			out, err := os.Create(dst + ".tmp")
			if err != nil {
				r.Close()
				return err
			}
			_, err = io.Copy(out, r)
			r.Close()
			if err = errors.Join(err, out.Close()); err != nil {
				return err
			}
			if err = os.Rename(dst+".tmp", dst); err != nil {
				return err
			}
			found++
		}
	}
	if found != len(want) {
		return errors.New("ملف ناقص في الأرشيف")
	}
	return nil
}
