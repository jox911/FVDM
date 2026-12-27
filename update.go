package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const version = "1.3.0"

// A new version is published as a GitHub release tagged vX.Y.Z with FVDM.exe attached.
// It is installed only after the user presses the update button.
var releaseBase = "https://github.com/jox911/FVDM/releases"

type Update struct {
	Version string  `json:"version"` // newer version available, or ""
	Running bool    `json:"running"`
	Percent float64 `json:"percent"`
	Error   string  `json:"error"`
}

func parseVersion(s string) (v [3]int, ok bool) {
	p := strings.Split(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "v"), ".")
	if len(p) > 3 {
		return v, false
	}
	for i, x := range p {
		n, err := strconv.Atoi(x)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func newer(tag, current string) bool {
	a, ok := parseVersion(tag)
	b, _ := parseVersion(current)
	if !ok {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// latestTag reads the tag from the redirect of /releases/latest.
func latestTag() string {
	c := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Get(releaseBase + "/latest")
	if err != nil {
		return ""
	}
	res.Body.Close()
	_, tag, _ := strings.Cut(res.Header.Get("Location"), "/releases/tag/")
	return tag
}

func (a *App) watchUpdates() {
	if exe, err := os.Executable(); err == nil {
		// Left over from the previous update; the old process may still be closing.
		for i := 0; i < 10; i++ {
			if err := os.Remove(exe + ".old"); err == nil || os.IsNotExist(err) {
				break
			}
			time.Sleep(time.Second)
		}
	}
	for {
		if tag := latestTag(); newer(tag, version) {
			a.mu.Lock()
			a.update.Version = tag
			a.mu.Unlock()
		}
		time.Sleep(6 * time.Hour)
	}
}

func (a *App) installUpdate() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.update.Running || a.update.Version == "" {
		return
	}
	tag := a.update.Version
	a.update.Running, a.update.Error, a.update.Percent = true, "", 0
	go func() {
		err := a.replaceSelf(tag)
		a.mu.Lock()
		if err != nil {
			a.update.Running, a.update.Error = false, "التحديث فشل: "+err.Error()
			a.mu.Unlock()
			return
		}
		a.restart = true
		quit := a.quit
		a.mu.Unlock()
		if quit != nil {
			quit()
		}
	}()
}

func (a *App) replaceSelf(tag string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	tmp := exe + ".new"
	defer os.Remove(tmp)
	err = a.fetch(releaseBase+"/download/"+tag+"/FVDM.exe", tmp, func(p float64) { a.update.Percent = p })
	if err != nil {
		return err
	}
	if err := checkExe(tmp); err != nil {
		return err
	}
	os.Remove(exe + ".old")
	// A running exe cannot be overwritten on Windows, but it can be renamed.
	if err := os.Rename(exe, exe+".old"); err != nil {
		return err
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Rename(exe+".old", exe)
		return err
	}
	return nil
}

func checkExe(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 2)
	st, err := f.Stat()
	if _, e := io.ReadFull(f, head); e != nil || err != nil || string(head) != "MZ" || st.Size() < 1<<20 {
		return errors.New("الملف اللي على GitHub مش برنامج سليم")
	}
	return nil
}

func relaunch() {
	if exe, err := os.Executable(); err == nil {
		exec.Command(exe).Start()
	}
}

func (a *App) wantsRestart() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.restart
}

// updateEngine keeps yt-dlp current, at most once a day.
func (a *App) updateEngine() {
	a.mu.Lock()
	due := time.Since(time.Unix(a.settings.EngineCheck, 0)) > 24*time.Hour && toolsReady()
	for _, t := range a.tasks {
		if t.Status == "downloading" || t.Status == "processing" || t.Status == "queued" {
			due = false
		}
	}
	if !due {
		a.mu.Unlock()
		return
	}
	a.engineBusy = true
	a.mu.Unlock()

	_, err := runEngineUpdate()

	a.mu.Lock()
	defer a.mu.Unlock()
	a.engineBusy = false
	if err == nil {
		a.settings.EngineCheck = time.Now().Unix()
	}
	a.schedule()
}
