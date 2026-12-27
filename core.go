package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxParallel = 3

type Task struct {
	ID      int      `json:"id"`
	URL     string   `json:"url"`
	Title   string   `json:"title"`
	Thumb   string   `json:"thumb"`
	Mode    string   `json:"mode"`
	Height  int      `json:"height"`
	AFormat string   `json:"aformat"`
	ABR     int      `json:"abr"`
	Dir     string   `json:"dir"`
	Status  string   `json:"status"`
	Stage   string   `json:"stage"`
	Percent float64  `json:"percent"`
	Speed   float64  `json:"speed"`
	ETA     float64  `json:"eta"`
	Done    float64  `json:"done"`
	Total   float64  `json:"total"`
	File    string   `json:"file"`
	Error   string   `json:"error"`
	Temps   []string `json:"temps"`

	cancel context.CancelFunc
	exited chan struct{}
}

type Settings struct {
	Dir         string `json:"dir"`
	EngineCheck int64  `json:"engineCheck"`
	DefMode     string `json:"defMode"`
	DefHeight   int    `json:"defHeight"`
	DefAudio    int    `json:"defAudio"`
	Lang        string `json:"lang"` // "ar" (default) or "en"
}

type App struct {
	mu       sync.Mutex
	tasks    []*Task
	next     int
	settings Settings
	setup    Setup
	closing  bool

	update     Update
	restart    bool
	quit       func()
	engineBusy bool
}

type apiReq struct {
	URL     string `json:"url"`
	ID      int    `json:"id"`
	Title   string `json:"title"`
	Thumb   string `json:"thumb"`
	Mode    string `json:"mode"`
	Height  int    `json:"height"`
	AFormat string `json:"aformat"`
	ABR     int    `json:"abr"`

	DefMode   string `json:"defMode"`
	DefHeight int    `json:"defHeight"`
	DefAudio  int    `json:"defAudio"`
	Lang      string `json:"lang"`
}

func dataDir() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = os.TempDir()
	}
	d = filepath.Join(d, "FVDM")
	os.MkdirAll(d, 0o755)
	return d
}

func newApp() *App {
	home, _ := os.UserHomeDir()
	return &App{next: 1, settings: Settings{Dir: filepath.Join(home, "Downloads", "FVDM")}}
}

type saved struct {
	Tasks    []*Task  `json:"tasks"`
	Next     int      `json:"next"`
	Settings Settings `json:"settings"`
}

func (a *App) load() {
	b, err := os.ReadFile(filepath.Join(dataDir(), "state.json"))
	if err != nil {
		return
	}
	var s saved
	if json.Unmarshal(b, &s) != nil {
		return
	}
	a.tasks, a.next = s.Tasks, max(s.Next, 1)
	if s.Settings.Dir != "" {
		a.settings = s.Settings
	}
	for _, t := range a.tasks {
		if t.Status == "downloading" || t.Status == "processing" || t.Status == "queued" {
			t.Status = "paused"
		}
		t.Speed, t.ETA = 0, 0
	}
}

// caller holds a.mu
func (a *App) save() {
	b, _ := json.Marshal(saved{a.tasks, a.next, a.settings})
	p := filepath.Join(dataDir(), "state.json")
	if os.WriteFile(p+".tmp", b, 0o600) == nil {
		os.Rename(p+".tmp", p)
	}
}

func (a *App) find(id int) *Task {
	for _, t := range a.tasks {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func (a *App) routes(api func(string, func(apiReq) (any, error))) {
	api("state", func(apiReq) (any, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		list := make([]Task, 0, len(a.tasks))
		for _, t := range a.tasks {
			list = append(list, *t)
		}
		return map[string]any{"tasks": list, "dir": a.settings.Dir, "setup": a.setup, "ready": toolsReady(), "version": version, "update": a.update, "settings": a.settings}, nil
	})
	api("settings", func(r apiReq) (any, error) {
		if r.DefMode != "audio" {
			r.DefMode = "video"
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.settings.DefMode = r.DefMode
		a.settings.DefHeight = max(r.DefHeight, 0)
		a.settings.DefAudio = min(max(r.DefAudio, 0), 3)
		a.save()
		return true, nil
	})
	api("lang", func(r apiReq) (any, error) {
		if r.Lang != "en" {
			r.Lang = "ar"
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.settings.Lang = r.Lang
		a.save()
		return true, nil
	})
	api("selfupdate", func(apiReq) (any, error) { a.installUpdate(); return true, nil })
	api("setup", func(apiReq) (any, error) { a.startSetup(); return true, nil })
	api("analyze", a.analyze)
	api("add", a.add)
	api("pause", func(r apiReq) (any, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if t := a.find(r.ID); t != nil && (t.Status == "downloading" || t.Status == "processing" || t.Status == "queued") {
			a.stop(t)
			t.Status = "paused"
			a.schedule()
		}
		return true, nil
	})
	api("resume", func(r apiReq) (any, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if t := a.find(r.ID); t != nil && (t.Status == "paused" || t.Status == "error") {
			t.Status, t.Error = "queued", ""
			a.schedule()
		}
		return true, nil
	})
	api("remove", func(r apiReq) (any, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		for i, t := range a.tasks {
			if t.ID != r.ID {
				continue
			}
			a.stop(t)
			a.tasks = append(a.tasks[:i], a.tasks[i+1:]...)
			// Remove only unfinished partial files; finished downloads stay.
			if t.Status != "done" {
				go cleanup(t.exited, append([]string(nil), t.Temps...))
			}
			a.schedule()
			break
		}
		return true, nil
	})
	api("folder", func(r apiReq) (any, error) {
		a.mu.Lock()
		dir, file := a.settings.Dir, ""
		if t := a.find(r.ID); t != nil {
			dir, file = t.Dir, t.File
		}
		a.mu.Unlock()
		os.MkdirAll(dir, 0o755)
		openFolder(dir, file)
		return true, nil
	})
	api("choosedir", func(apiReq) (any, error) {
		if d := chooseDir(); d != "" {
			a.mu.Lock()
			a.settings.Dir = d
			a.save()
			a.mu.Unlock()
		}
		return true, nil
	})
	api("update", func(apiReq) (any, error) {
		a.mu.Lock()
		for _, t := range a.tasks {
			if t.Status == "downloading" || t.Status == "processing" {
				a.mu.Unlock()
				return nil, errors.New("وقّف التحميلات الأول وبعدين حدّث")
			}
		}
		if a.engineBusy {
			a.mu.Unlock()
			return nil, errors.New("المحرك بيتحدّث دلوقتي")
		}
		a.engineBusy = true
		a.mu.Unlock()
		defer func() {
			a.mu.Lock()
			a.engineBusy = false
			a.schedule()
			a.mu.Unlock()
		}()
		if !toolsReady() {
			return nil, errors.New("أدوات التحميل لسه ما اتنزلتش")
		}
		out, err := runEngineUpdate()
		if err != nil {
			return nil, errors.New("التحديث فشل، اتأكد من النت")
		}
		if bytes.Contains(out, []byte("up to date")) {
			return map[string]string{"msg": "محرك التحميل محدّث بالفعل"}, nil
		}
		return map[string]string{"msg": "تم تحديث محرك التحميل"}, nil
	})
}

func runEngineUpdate() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, tool("yt-dlp"), "-U")
	hide(c)
	c.WaitDelay = 3 * time.Second
	return c.CombinedOutput()
}

func cleanup(exited chan struct{}, files []string) {
	if exited != nil {
		<-exited
	}
	for _, f := range files {
		for _, s := range []string{"", ".part", ".ytdl"} {
			os.Remove(f + s)
		}
		if m, err := filepath.Glob(globEscape(f) + ".part-Frag*"); err == nil {
			for _, x := range m {
				os.Remove(x)
			}
		}
	}
}

func globEscape(s string) string {
	return strings.NewReplacer("[", "[[]", "*", "[*]", "?", "[?]").Replace(s)
}

func baseArgs() []string {
	args := []string{"--ignore-config", "--no-playlist", "--encoding", "utf-8", "--no-colors"}
	if d := tool("deno"); d != "" {
		args = append(args, "--js-runtimes", "deno:"+d)
	}
	return args
}

type ytFormat struct {
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	VCodec string  `json:"vcodec"`
	ACodec string  `json:"acodec"`
	Size   float64 `json:"filesize"`
	Approx float64 `json:"filesize_approx"`
}

type quality struct {
	Height int     `json:"height"`
	Size   float64 `json:"size"`
}

func (a *App) analyze(r apiReq) (any, error) {
	u := strings.TrimSpace(r.URL)
	if !isHTTP(u) {
		return nil, errors.New("الرابط لازم يبدأ بـ http أو https")
	}
	if !toolsReady() {
		return nil, errors.New("نزّل أدوات التحميل الأول")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	args := append(baseArgs(), "-J", "--flat-playlist", "--", u)
	c := exec.CommandContext(ctx, tool("yt-dlp"), args...)
	hide(c)
	c.Cancel = func() error { killTree(c); return nil }
	c.WaitDelay = 3 * time.Second
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return nil, errors.New(friendly(errb.String()))
	}
	var info struct {
		Type      string     `json:"_type"`
		Title     string     `json:"title"`
		Thumbnail string     `json:"thumbnail"`
		Uploader  string     `json:"uploader"`
		Duration  float64    `json:"duration"`
		Formats   []ytFormat `json:"formats"`
	}
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		return nil, errors.New("ما قدرتش أقرأ بيانات الفيديو")
	}
	if info.Type == "playlist" {
		return nil, errors.New("ده رابط قائمة تشغيل، حط رابط فيديو واحد")
	}
	var audio float64
	for _, f := range info.Formats {
		if f.VCodec == "none" && f.ACodec != "none" {
			audio = max(audio, f.Size, f.Approx)
		}
	}
	best := map[int]float64{}
	for _, f := range info.Formats {
		if f.VCodec == "none" || f.Height <= 0 {
			continue
		}
		res := int(f.Height)
		if f.Width > 0 && f.Width < f.Height {
			res = int(f.Width)
		}
		if res < 100 {
			continue
		}
		size := max(f.Size, f.Approx)
		if size > 0 && f.ACodec == "none" {
			size += audio
		}
		best[res] = max(best[res], size)
	}
	qs := []quality{}
	for h, s := range best {
		qs = append(qs, quality{h, s})
	}
	sort.Slice(qs, func(i, j int) bool { return qs[i].Height > qs[j].Height })
	return map[string]any{"url": u, "title": info.Title, "thumb": info.Thumbnail, "uploader": info.Uploader, "duration": info.Duration, "qualities": qs}, nil
}

func (a *App) add(r apiReq) (any, error) {
	if !isHTTP(r.URL) {
		return nil, errors.New("رابط غير صحيح")
	}
	if r.Mode != "audio" {
		r.Mode = "video"
	}
	if r.AFormat != "m4a" {
		r.AFormat = "mp3"
	}
	if r.ABR != 128 && r.ABR != 192 {
		r.ABR = 320
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.tasks {
		if t.URL == r.URL && t.Mode == r.Mode && t.Height == r.Height && t.AFormat == r.AFormat && t.ABR == r.ABR && t.Status != "done" && t.Dir == a.settings.Dir {
			return nil, errors.New("التحميل ده موجود بالفعل في القائمة")
		}
	}
	t := &Task{ID: a.next, URL: r.URL, Title: r.Title, Thumb: r.Thumb, Mode: r.Mode, Height: r.Height,
		AFormat: r.AFormat, ABR: r.ABR, Dir: a.settings.Dir, Status: "queued"}
	a.next++
	a.tasks = append([]*Task{t}, a.tasks...)
	a.schedule()
	return true, nil
}

// caller holds a.mu
func (a *App) schedule() {
	defer a.save()
	if a.closing || a.engineBusy {
		return
	}
	running := 0
	for _, t := range a.tasks {
		if t.Status == "downloading" || t.Status == "processing" {
			running++
		}
	}
	for i := len(a.tasks) - 1; i >= 0 && running < maxParallel; i-- {
		if t := a.tasks[i]; t.Status == "queued" {
			a.start(t)
			running++
		}
	}
}

// caller holds a.mu
func (a *App) stop(t *Task) {
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.Speed, t.ETA = 0, 0
}

func taskArgs(t *Task) []string {
	args := baseArgs()
	args = append(args, "--no-quiet", "--newline", "--progress", "--no-simulate", "--continue", "--no-mtime",
		"--windows-filenames", "--retries", "10", "--fragment-retries", "10",
		"--progress-template", "download:@P|%(progress.downloaded_bytes)s|%(progress.total_bytes)s|%(progress.total_bytes_estimate)s|%(progress.speed)s|%(progress.eta)s|%(info.vcodec)s|%(progress.filename)s",
		"--print", "before_dl:@T|%(title)s",
		"--print", "after_move:@F|%(filepath)s",
		"-P", t.Dir)
	if f := tool("ffmpeg"); f != "" {
		args = append(args, "--ffmpeg-location", filepath.Dir(f))
	}
	if t.Mode == "audio" {
		q := strconv.Itoa(t.ABR) + "K"
		f := "ba/b"
		if t.AFormat == "m4a" {
			f, q = "ba[ext=m4a]/ba/b", "0"
		}
		tag := "audio"
		if t.AFormat == "mp3" {
			tag = q
		}
		args = append(args, "-f", f, "-x", "--audio-format", t.AFormat, "--audio-quality", q,
			"--embed-metadata", "-o", fmt.Sprintf("%%(title).80s [%%(id).20s %s].%%(ext)s", tag))
	} else {
		s := "res,fps,vcodec:h264,acodec:aac"
		tag := "best"
		if t.Height > 0 {
			s = fmt.Sprintf("res:%d,fps,vcodec:h264,acodec:aac", t.Height)
			tag = fmt.Sprintf("%dp", t.Height)
		}
		args = append(args, "-f", "bv*+ba/b", "-S", s, "--merge-output-format", "mp4",
			"-o", fmt.Sprintf("%%(title).80s [%%(id).20s %s].%%(ext)s", tag))
	}
	return append(args, "--", t.URL)
}

// caller holds a.mu
func (a *App) start(t *Task) {
	ctx, cancel := context.WithCancel(context.Background())
	prev := t.exited
	exited := make(chan struct{})
	t.cancel, t.exited = cancel, exited
	t.Status, t.Stage, t.Error = "downloading", "بنجهّز...", ""
	args := taskArgs(t)

	go func() {
		defer close(exited)
		if prev != nil {
			<-prev // make sure the paused process released its files
		}
		if ctx.Err() != nil {
			return
		}
		c := exec.CommandContext(ctx, tool("yt-dlp"), args...)
		hide(c)
		c.Cancel = func() error { killTree(c); return nil }
		c.WaitDelay = 3 * time.Second
		stdout, _ := c.StdoutPipe()
		var errb bytes.Buffer
		c.Stderr = &errb
		err := c.Start()
		if err == nil {
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 64*1024), 1<<20)
			for sc.Scan() {
				a.mu.Lock()
				if ctx.Err() == nil {
					parseLine(t, sc.Text())
				}
				a.mu.Unlock()
			}
			err = c.Wait()
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if ctx.Err() != nil {
			return // paused or removed
		}
		cancel()
		t.cancel = nil
		t.Speed, t.ETA = 0, 0
		if err != nil {
			t.Status, t.Error = "error", friendly(errb.String())
		} else {
			t.Status, t.Stage, t.Percent, t.Temps = "done", "", 100, nil
			if st, e := os.Stat(t.File); e == nil {
				t.Total = float64(st.Size())
			}
		}
		a.schedule()
	}()
}

func num(s string) float64 {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return f
}

func parseLine(t *Task, line string) {
	switch {
	case strings.HasPrefix(line, "@T|"):
		t.Title = line[3:]
	case strings.HasPrefix(line, "@F|"):
		t.File = line[3:]
	case strings.HasPrefix(line, "@P|"):
		p := strings.SplitN(line, "|", 8)
		if len(p) < 8 {
			return
		}
		t.Status = "downloading"
		t.Done = num(p[1])
		t.Total = num(p[2])
		if t.Total == 0 {
			t.Total = num(p[3])
		}
		t.Speed, t.ETA = num(p[4]), num(p[5])
		if t.Total > 0 {
			t.Percent = min(100, t.Done*100/t.Total)
		}
		switch {
		case t.Mode == "audio":
			t.Stage = "بنحمّل الصوت"
		case p[6] == "none":
			t.Stage = "بنحمّل مسار الصوت"
		default:
			t.Stage = "بنحمّل الفيديو"
		}
		f := p[7]
		for _, x := range t.Temps {
			if x == f {
				return
			}
		}
		t.Temps = append(t.Temps, f)
	case strings.HasPrefix(line, "[Merger]"):
		t.Status, t.Stage, t.Speed, t.ETA = "processing", "بندمج الصوت مع الفيديو", 0, 0
	case strings.HasPrefix(line, "[ExtractAudio]"):
		t.Status, t.Stage, t.Speed, t.ETA = "processing", "بنحوّل الصوت", 0, 0
	}
}

func friendly(s string) string {
	l := strings.ToLower(s)
	for _, m := range [][2]string{
		{"unsupported url", "الموقع أو الرابط ده مش مدعوم"},
		{"drm", "الفيديو ده محمي (DRM) ومش ممكن يتحمّل"},
		{"private video", "الفيديو خاص"},
		{"sign in", "الموقع طالب تسجيل دخول للفيديو ده"},
		{"login", "الموقع طالب تسجيل دخول للفيديو ده"},
		{"video unavailable", "الفيديو مش متاح"},
		{"http error 404", "الرابط مش موجود (404)"},
		{"http error 403", "الموقع رفض التحميل (403). جرّب تدوس «تحديث المحرك»"},
		{"no space left", "مفيش مساحة كفاية على الهارد"},
		{"getaddrinfo", "مشكلة في الاتصال بالنت"},
		{"timed out", "الاتصال أخد وقت طويل، جرّب تاني"},
	} {
		if strings.Contains(l, m[0]) {
			return m[1]
		}
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	last := lines[len(lines)-1]
	if r := []rune(last); len(r) > 160 {
		last = string(r[:160]) + "…"
	}
	if last == "" {
		return "حصلت مشكلة، جرّب تاني"
	}
	return "حصلت مشكلة: " + last
}

func (a *App) busy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setup.Running {
		return true
	}
	for _, t := range a.tasks {
		if t.Status == "downloading" || t.Status == "processing" || t.Status == "queued" {
			return true
		}
	}
	return false
}

func (a *App) shutdown() {
	a.mu.Lock()
	a.closing = true
	var wait []chan struct{}
	for _, t := range a.tasks {
		if t.cancel != nil {
			a.stop(t)
			t.Status = "paused"
			wait = append(wait, t.exited)
		} else if t.Status == "queued" {
			t.Status = "paused"
		}
	}
	a.save()
	a.mu.Unlock()
	for _, c := range wait {
		select {
		case <-c:
		case <-time.After(4 * time.Second):
		}
	}
}
