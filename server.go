package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"
)

//go:embed ui
var ui embed.FS

func hasIcon(repo string) bool {
	_, err := fs.Stat(ui, "ui/icons/"+repo+".png")
	return err == nil
}

// The window talks to this server. It listens only on this PC, and every request needs the key
// made at start-up, so no website or other user can reach it.
func (l *launcher) serve() (ln net.Listener, key string, err error) {
	b := make([]byte, 24)
	if _, err = rand.Read(b); err != nil {
		return
	}
	key = hex.EncodeToString(b)
	if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		return
	}
	go http.Serve(ln, l.handler(ln.Addr().String(), key))
	return
}

func (l *launcher) handler(host, key string) http.Handler {
	mux := http.NewServeMux()
	page, _ := fs.ReadFile(ui, "ui/index.html")
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-src https:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Write([]byte(strings.Replace(string(page), "{{KEY}}", key, 1)))
	})
	files, _ := fs.Sub(ui, "ui/icons")
	mux.Handle("GET /icons/", http.StripPrefix("/icons/", http.FileServerFS(files)))
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { reply(w, l.state(), nil) })
	mux.HandleFunc("GET /api/licence", func(w http.ResponseWriter, r *http.Request) {
		ctx, stop := context.WithTimeout(r.Context(), 40*time.Second)
		defer stop()
		parts, text, err := l.droid.parts(ctx)
		var n int64
		for _, p := range parts {
			n += p.Size
		}
		reply(w, map[string]string{"text": text, "size": bytes(n)}, err)
	})
	post := func(path string, do func(in map[string]string) error) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			in := map[string]string{}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
				http.Error(w, "bad request", 400)
				return
			}
			reply(w, map[string]bool{"ok": true}, do(in))
		})
	}
	post("/api/check", func(map[string]string) error { l.check(time.Minute); return nil })
	post("/api/act", func(in map[string]string) error { return l.act(in["id"], in["action"], in["pick"]) })
	post("/api/all", func(map[string]string) error { l.updateAll(); return nil })
	post("/api/cancel", func(in map[string]string) error { l.cancel(in["id"]); return nil })
	post("/api/sandbox", func(in map[string]string) error { return l.sandbox(in["which"], in["action"]) })
	post("/api/self", func(map[string]string) error { return l.updateSelf() })
	post("/api/signin", func(in map[string]string) error { return setSignIn(in["on"] == "yes") })
	post("/api/focus", func(map[string]string) error { focusWindow(); return nil })
	post("/api/link", func(in map[string]string) error {
		if in["what"] == "me" {
			if in["repo"] == "site" {
				return openLink("https://nadecbiju.me/")
			}
			return openLink("https://github.com/" + owner)
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, f := range l.found { // only addresses that came from GitHub's own list
			if f.Repo.Name == in["repo"] {
				if in["what"] == "web" {
					return openLink(f.Builds["web"].URL)
				}
				return openLink("https://github.com/" + owner + "/" + f.Repo.Name)
			}
		}
		return nil
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Key")
		if r.URL.Path == "/" {
			got = r.URL.Query().Get("key")
		}
		if r.Host != host || !strings.HasPrefix(r.URL.Path, "/icons/") && subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
			http.Error(w, "not allowed", 403)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(409)
		v = map[string]string{"error": strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + "."}
	}
	json.NewEncoder(w).Encode(v)
}

func (l *launcher) state() map[string]any {
	l.stateMu.Lock()
	droidOn, phoneOn := l.droidOn, l.phoneOn
	l.stateMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	jobs := map[string]job{}
	for _, n := range []string{"check", "all", "android", "ios", "self"} {
		if j := l.jobs[n]; j != nil {
			jobs[n] = *j
		}
	}
	apps, updates := l.apps(), 0
	for _, a := range apps {
		for _, t := range a.Targets {
			if t.Status == "update" {
				updates++
			}
		}
	}
	setTitle(updates)
	self := ""
	if l.self != nil {
		self = l.self.Label
	}
	checked := ""
	if !l.set.Checked.IsZero() {
		checked = l.set.Checked.Local().Format("15:04, 2 Jan")
	}
	free := ""
	if n := freeSpace(l.dir); n >= 0 {
		free = bytes(n)
	}
	return map[string]any{
		"version": version, "self": self, "apps": apps, "updates": updates, "checked": checked,
		"problem": l.problem, "jobs": jobs, "signin": signInOn(),
		"android": map[string]any{"ready": l.droid.ready(), "running": droidOn},
		"ios":     map[string]any{"app": l.phone.installed(), "phone": l.phone.phone(), "running": phoneOn},
		"pc":      map[string]any{"memory": memoryGB(), "graphics": graphics(), "free": free},
	}
}
