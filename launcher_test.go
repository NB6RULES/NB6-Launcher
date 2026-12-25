package main

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func init() { testMode = true }

func sha(b string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(b))) }

type fakeHub struct {
	*httptest.Server
	calls   atomic.Int32
	answers map[string]string
	limited atomic.Bool
}

func hub(t *testing.T) *fakeHub {
	h := &fakeHub{answers: map[string]string{}}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f, ok := strings.CutPrefix(r.URL.Path, "/dl/"); ok {
			io.WriteString(w, f)
			return
		}
		h.calls.Add(1)
		if h.limited.Load() {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
			w.WriteHeader(403)
			return
		}
		a, ok := h.answers[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			return
		}
		tag := `"` + sha(a) + `"`
		w.Header().Set("ETag", tag)
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(304)
			return
		}
		io.WriteString(w, a)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHub) release(tag, name string, pre bool, date string, files ...string) string {
	var as []string
	for i := 0; i < len(files); i += 2 {
		as = append(as, fmt.Sprintf(`{"name":%q,"size":%d,"digest":%q,"browser_download_url":"%s/dl/%s","updated_at":%q}`,
			files[i], len(files[i+1]), sha(files[i+1]), h.URL, files[i+1], date))
	}
	return fmt.Sprintf(`{"tag_name":%q,"name":%q,"prerelease":%v,"assets":[%s]}`, tag, name, pre, strings.Join(as, ","))
}
func (h *fakeHub) repo(name, pushed string, rels ...string) {
	h.answers["/repos/NB6RULES/"+name+"/releases"] = "[" + strings.Join(rels, ",") + "]"
	list := strings.TrimSuffix(h.answers["/users/NB6RULES/repos"], "]")
	if list == "" {
		list = "["
	} else {
		list += ","
	}
	h.answers["/users/NB6RULES/repos"] = list + fmt.Sprintf(`{"name":%q,"pushed_at":%q}]`, name, pushed)
}

func lab(t *testing.T, h *fakeHub) *launcher {
	dir := t.TempDir()
	l := newLauncher(filepath.Join(dir, "NB6Launcher"), dir, filepath.Join(dir, "roaming"))
	l.gh.api = h.URL
	return l
}
func wait(t *testing.T, l *launcher, job string) string {
	t.Helper()
	for i := 0; l.busy(job); i++ {
		if i > 400 {
			t.Fatal(job, "never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if j := l.jobs[job]; j != nil {
		return j.Error
	}
	return ""
}
func (l *launcher) recheck(t *testing.T) { t.Helper(); l.check(0); wait(t, l, "check") }

func TestLabels(t *testing.T) {
	for _, c := range [][3]string{
		{"v1.1.7", "Quiet Feed 1.1.7", "1.1.7"}, {"v3.1.1-b27", "", "3.1.1 (27)"}, {"build-11", "PSU Studio build 11", "build 11"},
		{"analyzer-latest", "OBRA Run Analyzer for Windows: 1.3.1 (build 10)", "1.3.1 (10)"}, {"android-preview", "Android app (android-preview)", "14 Dec 2026"},
	} {
		if got := label(ghRelease{Tag: c[0], Name: c[1]}, ghAsset{UpdatedAt: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}); got != c[2] {
			t.Errorf("%s: %q, want %q", c[0], got, c[2])
		}
	}
	if !newer("1.10.0", "1.9.9") || newer("1.1.0", "1.1.0") || newer("1.0", "1.0.1") {
		t.Error("version order")
	}
}

// OBRA Essentials publishes iPhone, Windows and Android builds under three kinds of tag.
func TestPicksTheRightBuilds(t *testing.T) {
	h := hub(t)
	h.repo("OBRA-Essentials", "1",
		h.release("ci-test", "CI", true, "2026-12-18T23:00:00Z", "log.txt", "x"),
		h.release("v3.1.1-b27", "", false, "2026-12-18T22:00:00Z", "OBRA-Essentials.ipa", "new"),
		h.release("v3.1.0-b25", "", false, "2026-12-18T21:00:00Z", "OBRA-Essentials.ipa", "old"),
		h.release("android-preview", "", true, "2026-12-14T00:00:00Z", "OBRA-Essentials.apk", "apk"),
		h.release("analyzer-latest", "1.3.1 (build 10)", false, "2026-11-16T00:00:00Z", "OBRA-Run-Analyzer.exe", "exe", "demo-runs.zip", "z"))
	h.repo("PSU", "1", h.release("build-11", "", false, "2026-11-13T00:00:00Z", "PSU-Studio-linux-x86_64", "l", "PSU-Studio.exe", "MZ"))
	l := lab(t, h)
	l.recheck(t)
	for id, want := range map[string]string{"OBRA-Essentials/ios": "3.1.1 (27)", "OBRA-Essentials/windows": "1.3.1 (10)", "PSU/windows": "build 11"} {
		if x := l.target(id); x == nil || x.Latest != want {
			t.Errorf("%s: %+v", id, x)
		}
	}
	if x := l.target("OBRA-Essentials/android"); x == nil || !x.Preview {
		t.Error("the preview APK should be offered when there is no other")
	}
}

func TestWindowsLifeCycle(t *testing.T) {
	h := hub(t)
	one := h.release("v1.0", "", false, "2026-01-01T00:00:00Z", "App.exe", "MZ-one")
	h.repo("App", "1", one)
	l := lab(t, h)
	l.recheck(t)
	id := "App/windows"
	if s := l.target(id).Status; s != "new" {
		t.Fatal(s)
	}
	l.act(id, "update", "")
	if e := wait(t, l, id); e != "" {
		t.Fatal(e)
	}
	if x := l.target(id); x.Status != "current" || x.Installed != "1.0" {
		t.Fatalf("%+v", x)
	}
	h.answers["/repos/NB6RULES/App/releases"] = "[" + h.release("v1.1", "", false, "2026-02-01T00:00:00Z", "App.exe", "MZ-two") + "," + one + "]"
	l.recheck(t)
	if x := l.target(id); x.Status != "update" || x.Installed != "1.0" || x.Latest != "1.1" {
		t.Fatalf("%+v", x)
	}
	// The app updates itself: the launcher must notice without being told.
	os.WriteFile(l.target(id).Path, []byte("MZ-two"), 0o755)
	os.Chtimes(l.target(id).Path, time.Now(), time.Now().Add(time.Minute))
	if x := l.target(id); x.Status != "current" || x.Installed != "1.1" {
		t.Fatalf("%+v", x)
	}
}

func TestBadDownloadIsRefused(t *testing.T) {
	h := hub(t)
	r := h.release("v1.0", "", false, "2026-01-01T00:00:00Z", "App.exe", "good")
	h.repo("App", "1", strings.Replace(r, sha("good"), sha("evil"), 1))
	l := lab(t, h)
	l.recheck(t)
	l.act("App/windows", "update", "")
	if e := wait(t, l, "App/windows"); !strings.Contains(e, "checksum") {
		t.Fatal(e)
	}
	if l.target("App/windows").Status != "new" {
		t.Fatal("the bad file was kept")
	}
	if download(context.Background(), l.client, "https://example.com/x.exe", filepath.Join(t.TempDir(), "x"), 1, "", nil) == nil {
		t.Fatal("other hosts must be refused")
	}
}

func TestLimitKeepsLastAnswer(t *testing.T) {
	h := hub(t)
	h.repo("App", "1", h.release("v1.0", "", false, "2026-01-01T00:00:00Z", "App.exe", "MZ"))
	l := lab(t, h)
	l.recheck(t)
	h.limited.Store(true)
	l.recheck(t)
	if l.target("App/windows") == nil || !strings.Contains(l.problem, "60 checks an hour") {
		t.Fatal(l.problem)
	}
	n := h.calls.Load()
	l.recheck(t)
	if h.calls.Load() != n {
		t.Fatal("asked GitHub again while limited")
	}
}

func TestQuietReposAreNotAskedAgain(t *testing.T) {
	h := hub(t)
	h.repo("App", "1", h.release("v1.0", "", false, "2026-01-01T00:00:00Z", "App.exe", "MZ"))
	for i := 0; i < 12; i++ {
		h.repo(fmt.Sprint("notes", i), "1")
	}
	l := lab(t, h)
	l.recheck(t)
	first := h.calls.Load()
	l.recheck(t)
	if n := h.calls.Load() - first; n != 3 { // list, App, the launcher itself
		t.Fatal(n, "requests for a repeat check")
	}
	t.Log("first check:", first, "requests")
}

func TestFileInRepoRoot(t *testing.T) {
	h := hub(t)
	h.repo("Tool", "1")
	git := fmt.Sprintf("%x", sha1.Sum([]byte("blob 4\x00MZgo")))
	h.answers["/repos/NB6RULES/Tool/contents/"] = fmt.Sprintf(`[{"name":"Tool.exe","type":"file","size":4,"sha":%q,"download_url":"%s/dl/MZgo"}]`, git, h.URL)
	h.answers["/repos/NB6RULES/Tool/commits"] = `[{"commit":{"committer":{"date":"2026-03-23T13:00:00Z"}}}]`
	l := lab(t, h)
	l.recheck(t)
	l.act("Tool/windows", "update", "")
	if e := wait(t, l, "Tool/windows"); e != "" {
		t.Fatal(e)
	}
	if x := l.target("Tool/windows"); x.Status != "current" || x.Installed != "23 Mar 2026" {
		t.Fatalf("%+v", x)
	}
}

func TestPackageNames(t *testing.T) {
	root := os.Getenv("NB6_REPOS")
	if root == "" {
		t.Skip("NB6_REPOS is not set")
	}
	for f, want := range map[string]string{
		"Bahrain-Speed-Camera/BahrainSpeedCamera.apk": "com.example.bahrainspeedcamera", "Tool-Track/ToolTrack.apk": "com.layer6.tooltrack",
		"QuietFeed.apk": "com.nb6rules.quietfeed", "OBRA-Essentials.apk": "",
		"Tool-Track/ToolTrack.ipa": "", "QuietFeed.ipa": "", "OBRA-Essentials.ipa": "com.nb6rules.obraessentials", "TeleStream.ipa": "com.telestream.TeleStream",
	} {
		read := apkPackage
		if strings.HasSuffix(f, ".ipa") {
			read = ipaBundle
		}
		got, err := read(filepath.Join(root, f))
		if err != nil || want != "" && got != want {
			t.Errorf("%s: %q %v", f, got, err)
		}
		t.Log(f, got)
	}
}

func TestUnsafeZip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.zip")
	f, _ := os.Create(p)
	z := zip.NewWriter(f)
	w, _ := z.Create("../out.txt")
	w.Write([]byte("x"))
	z.Close()
	f.Close()
	if unzip(context.Background(), p, filepath.Join(t.TempDir(), "in"), func(int64, int64) {}) == nil {
		t.Fatal("escaped its folder")
	}
}

func TestOnlyTheWindowMayAsk(t *testing.T) {
	l := lab(t, hub(t))
	s := httptest.NewServer(nil)
	defer s.Close()
	host := strings.TrimPrefix(s.URL, "http://")
	s.Config.Handler = l.handler(host, "secret")
	ask := func(host, key string) int {
		r, _ := http.NewRequest("GET", s.URL+"/api/state", nil)
		r.Host = host
		r.Header.Set("X-Key", key)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	if ask(host, "secret") != 200 || ask(host, "") != 403 || ask("evil.example", "secret") != 403 {
		t.Fatal("key or host not checked")
	}
}

// The Android side runs against small stand-ins for Google's adb and emulator.
func TestAndroidSandbox(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts")
	}
	pack := func(files map[string]string) []byte {
		p := filepath.Join(t.TempDir(), "p.zip")
		f, _ := os.Create(p)
		z := zip.NewWriter(f)
		for n, b := range files {
			w, _ := z.Create(n)
			io.WriteString(w, b)
		}
		z.Close()
		f.Close()
		b, _ := os.ReadFile(p)
		return b
	}
	state := t.TempDir()
	adb := "#!/bin/sh\necho \"$@\" >> " + state + "/log\ncase \"$*\" in\n*boot_completed*) echo 1;;\n*\"pm path\"*) [ -f " + state + "/have ] && echo package:/x;;\n*install*) touch " + state + "/have; echo Success;;\nesac\n"
	files := map[string][]byte{
		"platform-tools_r37.0.3-win.zip":        pack(map[string]string{"platform-tools/adb": adb}),
		"emulator-windows_x64-1.zip":            pack(map[string]string{"emulator/emulator": "#!/bin/sh\n[ \"$1\" = -accel-check ] && exit 0\ntouch " + state + "/started\nsleep 3\n"}),
		"sys-img/google_apis/x86_64-35_r09.zip": pack(map[string]string{"x86_64/system.img": "img"}),
	}
	entry := func(path, os, arch, file, url string, major int) string {
		return fmt.Sprintf(`<remotePackage path=%q><revision><major>%d</major></revision><display-name>n</display-name><uses-license ref="android-sdk-license"/><channelRef ref="channel-0"/><archives><archive><complete><size>1</size><checksum type="sha1">00</checksum><url>linux.zip</url></complete><host-os>linux</host-os></archive><archive><complete><size>%d</size><checksum type="sha1">%x</checksum><url>%s</url></complete>%s%s</archive></archives></remotePackage>`,
			path, major, len(files[file]), sha1.Sum(files[file]), url, os, arch)
	}
	head := `<?xml version="1.0"?><sdk:sdk-repository xmlns:sdk="http://schemas.android.com/sdk/android/repo/repository2/03"><license id="android-sdk-license" type="text">Terms &amp; conditions</license><channel id="channel-0">stable</channel><channel id="channel-3">canary</channel>`
	win, x64 := "<host-os>windows</host-os>", "<host-arch>x64</host-arch>"
	beta := strings.Replace(entry("emulator", win, x64, "emulator-windows_x64-1.zip", "beta.zip", 99), "channel-0", "channel-3", 1)
	tools := head + entry("platform-tools", win, "", "platform-tools_r37.0.3-win.zip", "platform-tools_r37.0.3-win.zip", 37) + beta + entry("emulator", win, x64, "emulator-windows_x64-1.zip", "emulator-windows_x64-1.zip", 37) + "</sdk:sdk-repository>"
	images := head + entry(wantImage, "", "", "sys-img/google_apis/x86_64-35_r09.zip", "x86_64-35_r09.zip", 9) + "</sdk:sdk-repository>"
	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch p := r.URL.Path[1:]; p {
		case "repository2-3.xml":
			io.WriteString(w, tools)
		case "sys-img/google_apis/sys-img2-3.xml":
			io.WriteString(w, images)
		default:
			w.Write(files[p])
		}
	}))
	defer g.Close()
	h := hub(t)
	l := lab(t, h)
	l.droid.base = g.URL + "/"
	if _, text, err := l.droid.parts(context.Background()); err != nil || text != "Terms & conditions" {
		t.Fatal(text, err)
	}
	l.sandbox("android", "setup")
	if e := wait(t, l, "android"); e != "" || !l.droid.ready() {
		t.Fatal(e)
	}
	ini, _ := os.ReadFile(filepath.Join(l.droid.dir, "avd", "NB6.avd", "config.ini"))
	if !strings.Contains(string(ini), "image.sysdir.1=system-images/android-35/google_apis/x86_64/") {
		t.Fatal(string(ini))
	}
	apk := os.Getenv("NB6_REPOS")
	if apk == "" {
		t.Skip("NB6_REPOS is not set")
	}
	b, _ := os.ReadFile(filepath.Join(apk, "QuietFeed.apk"))
	files["q.apk"] = b
	rel := func(tag, digest string) string {
		return fmt.Sprintf(`[{"tag_name":%q,"assets":[{"name":"QuietFeed.apk","size":%d,"digest":%q,"browser_download_url":"%s/q.apk","updated_at":"2026-12-24T10:00:00Z"}]}]`, tag, len(b), digest, g.URL)
	}
	h.repo("QuietFeed", "1")
	h.answers["/repos/NB6RULES/QuietFeed/releases"] = rel("v1.1.7", sha(string(b)))
	l.recheck(t)
	ln, err := net.Listen("tcp", "127.0.0.1:"+consolePort)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	l.act("QuietFeed/android", "open", "")
	if e := wait(t, l, "QuietFeed/android"); e != "" {
		t.Fatal(e)
	}
	if x := l.target("QuietFeed/android"); x.Status != "current" || x.Installed != "1.1.7" {
		t.Fatalf("%+v", x)
	}
	log, _ := os.ReadFile(state + "/log")
	if !strings.Contains(string(log), "-s emulator-5584 shell monkey -p com.nb6rules.quietfeed") {
		t.Fatal(string(log))
	}
	h.answers["/repos/NB6RULES/QuietFeed/releases"] = rel("v1.1.8", sha("next"))
	l.recheck(t)
	if x := l.target("QuietFeed/android"); x.Status != "update" || x.Installed != "1.1.7" {
		t.Fatalf("%+v", x)
	}
	files["q.apk"] = b
	ln.Close()
	l.sandbox("android", "delete")
	if e := wait(t, l, "android"); e != "" || l.droid.ready() || l.target("QuietFeed/android").Installed != "" {
		t.Fatal("not deleted", e)
	}
}

// The iPhone side runs against a stand-in for the control service in vphone-windows.
func TestIPhoneSandbox(t *testing.T) {
	root := os.Getenv("NB6_REPOS")
	if root == "" {
		t.Skip("NB6_REPOS is not set")
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	var got []string
	var sent int64
	has := false
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			func() {
				defer c.Close()
				r := bufio.NewReader(c)
				if s, _ := r.ReadString('\n'); s != "CONNECT 1339\n" {
					return
				}
				io.WriteString(c, "OK 1\n")
				q, err := http.ReadRequest(r)
				if err != nil {
					return
				}
				body, _ := io.ReadAll(q.Body)
				out := `{"ok":true}`
				if q.URL.Path == "/v1/files/content" {
					sent = int64(len(body))
					got = append(got, "put "+q.URL.Query().Get("path"))
				} else if q.URL.Path == "/v1/rpc" {
					var m struct {
						Method string
						Params map[string]any
					}
					json.Unmarshal(body, &m)
					got = append(got, strings.TrimSpace(fmt.Sprint(m.Method, " ", m.Params["bundle_id"])))
					has = has || m.Method == "apps.install"
					out = `{"result":{"apps":[]}}`
					if has {
						out = `{"result":{"apps":[{"bundle_id":"com.telestream.TeleStream"}]}}`
					}
				}
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(out), out)
				io.Copy(io.Discard, r) // like the real one, it stays open after answering
			}()
		}
	}()
	b, _ := os.ReadFile(filepath.Join(root, "TeleStream.ipa"))
	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(b) }))
	defer g.Close()
	h := hub(t)
	h.repo("TeleStream", "1")
	h.answers["/repos/NB6RULES/TeleStream/releases"] = fmt.Sprintf(`[{"tag_name":"v1.62","assets":[{"name":"TeleStream.ipa","size":%d,"digest":%q,"browser_download_url":"%s/t.ipa","updated_at":"2026-11-07T07:00:00Z"}]}]`, len(b), sha(string(b)), g.URL)
	l := lab(t, h)
	l.phone.addr = ln.Addr().String()
	made := filepath.Join(l.phone.local, "vphone-windows", "phone")
	os.MkdirAll(made, 0o755)
	for _, f := range []string{"Disk.img", "nvram.bin", "ecid", "config.plist"} {
		os.WriteFile(filepath.Join(made, f), nil, 0o644)
	}
	l.recheck(t)
	l.act("TeleStream/ios", "open", "")
	if e := wait(t, l, "TeleStream/ios"); e != "" {
		t.Fatal(e)
	}
	if x := l.target("TeleStream/ios"); x.Status != "current" || x.Installed != "1.62" || sent != int64(len(b)) {
		t.Fatalf("%+v sent %d", x, sent)
	}
	if last := got[len(got)-1]; last != "apps.launch com.telestream.TeleStream" {
		t.Fatal(got)
	}
	got = nil
	l.act("TeleStream/ios", "open", "")
	wait(t, l, "TeleStream/ios")
	for _, s := range got {
		if strings.HasPrefix(s, "put") {
			t.Fatal("sent the app again although it was there")
		}
	}
}

func TestRollBack(t *testing.T) {
	h := hub(t)
	one := h.release("v1.0", "", false, "2026-01-01T00:00:00Z", "App.exe", "MZ-one")
	two := h.release("v1.1", "", false, "2026-02-01T00:00:00Z", "App.exe", "MZ-two")
	h.repo("App", "1", two, one)
	l := lab(t, h)
	l.recheck(t)
	id := "App/windows"
	l.act(id, "update", "")
	wait(t, l, id)
	x := l.target(id)
	if len(x.Versions) != 2 || !x.Versions[0].Have || x.Versions[1].Label != "1.0" {
		t.Fatalf("%+v", x.Versions)
	}
	l.act(id, "update", x.Versions[1].Pick)
	if e := wait(t, l, id); e != "" {
		t.Fatal(e)
	}
	if x = l.target(id); x.Installed != "1.0" || x.Status != "held" || l.state()["updates"] != 0 {
		t.Fatalf("%+v", x)
	}
	h.answers["/repos/NB6RULES/App/releases"] = "[" + h.release("v1.2", "", false, "2026-03-01T00:00:00Z", "App.exe", "MZ-three") + "," + two + "," + one + "]"
	l.recheck(t)
	if x = l.target(id); x.Status != "update" || x.Latest != "1.2" {
		t.Fatalf("a version after the skipped one must be offered: %+v", x)
	}
	if l.act(id, "update", "https://example.com/other.exe") == nil {
		t.Fatal("only published versions may be chosen")
	}
}

func TestSources(t *testing.T) {
	rel := []ghRelease{{Tag: "v1", Assets: []ghAsset{{Name: "source.json"}}}}
	if s := source("QuietFeed", rel); s != "https://github.com/NB6RULES/QuietFeed/releases/latest/download/source.json" {
		t.Error(s)
	}
	if source("TeleStream", nil) == "" || source("OBRA-Essentials", nil) == "" || source("Tool-Track", nil) != "" {
		t.Error("catalog sources")
	}
}

// A new launcher is announced, and nothing is downloaded until the user asks.
func TestLauncherUpdateWaitsForTheUser(t *testing.T) {
	h := hub(t)
	h.repo("App", "1", h.release("v1.0", "", false, "2026-01-01T00:00:00Z", "App.exe", "MZ"))
	h.answers["/repos/NB6RULES/NB6-Launcher/releases"] = "[" + h.release("v99.0.0", "", false, "2026-12-30T00:00:00Z", selfFile, "MZ-next") + "]"
	l := lab(t, h)
	l.recheck(t)
	if s := l.state(); s["self"] != "99.0.0" {
		t.Fatal("the new version was not announced")
	}
	if l.busy("self") || l.jobs["self"] != nil {
		t.Fatal("it started by itself")
	}
	h.answers["/repos/NB6RULES/NB6-Launcher/releases"] = "[" + h.release("v"+version, "", false, "2026-12-30T00:00:00Z", selfFile, "MZ") + "]"
	l = lab(t, h)
	l.recheck(t)
	if s := l.state(); s["self"] != "" {
		t.Fatal("offered the version already running")
	}
}

// PhonePad comes as an installer, and older copies came from a zip.
func TestInstallerApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a stand-in for the installer")
	}
	h := hub(t)
	h.repo("PhonePad", "1", h.release("v1.3.0", "", false, "2026-12-25T15:00:00Z", "PhonePad-Setup.exe", "MZ-setup"),
		h.release("v1.1.0", "", false, "2026-12-25T14:00:00Z", "PhonePad.zip", "zip"))
	l := lab(t, h)
	put := func(f, s string) { writeFile(filepath.Join(l.phone.local, filepath.FromSlash(f)), []byte(s)) }
	put("PhonePad/app/VERSION", "1.1.0\n")
	l.recheck(t)
	id := "PhonePad/windows"
	if x := l.target(id); x.Status != "update" || x.Installed != "1.1.0" || x.Path != "" || len(x.Versions) != 1 {
		t.Fatalf("%+v", x)
	}
	ran := ""
	setTestSetup(func(p string) error {
		b, _ := os.ReadFile(p)
		ran = string(b)
		put("Programs/PhonePad/PhonePad.exe", "MZ")
		put("Programs/PhonePad/_internal/VERSION", "1.3.0")
		return nil
	})
	l.act(id, "update", "")
	if e := wait(t, l, id); e != "" || ran != "MZ-setup" {
		t.Fatal(e, ran)
	}
	if x := l.target(id); x.Status != "current" || x.Installed != "1.3.0" || !strings.HasSuffix(x.Path, "PhonePad.exe") {
		t.Fatalf("%+v", x)
	}
}
