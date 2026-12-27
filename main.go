package main

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed ui/index.html
var uiFS embed.FS

var lastPing atomic.Int64

func main() {
	app := newApp()
	app.load()

	b := make([]byte, 16)
	rand.Read(b)
	token := hex.EncodeToString(b)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fatal(err.Error())
	}
	host := ln.Addr().String()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || r.URL.Query().Get("t") != token {
			http.NotFound(w, r)
			return
		}
		page, _ := uiFS.ReadFile("ui/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	api := func(name string, fn func(req apiReq) (any, error)) {
		mux.HandleFunc("/api/"+name, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.Header.Get("X-FVDM") != token {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var req apiReq
			json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
			lastPing.Store(time.Now().Unix())
			out, err := fn(req)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				out = map[string]string{"error": err.Error()}
			}
			json.NewEncoder(w).Encode(out)
		})
	}
	app.routes(api)

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)

	url := "http://" + host + "/?t=" + token
	data := filepath.Join(dataDir(), "webview")
	os.MkdirAll(data, 0o755)
	go app.watchUpdates()
	go app.updateEngine()
	runWindow(url, data, app)
	app.shutdown()
	if app.wantsRestart() {
		relaunch()
	}
}

func isHTTP(u string) bool {
	l := strings.ToLower(u)
	return strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://")
}
