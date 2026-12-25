package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var version = "1.0.0"

var testMode bool // lets tests download from this machine

// job is one thing in progress, shown on the app or sandbox it belongs to.
type job struct {
	Text  string  `json:"text"`
	Part  float64 `json:"part"` // 0 to 1, or below 0 when there is no telling
	Error string  `json:"error,omitempty"`
	Fix   string  `json:"fix,omitempty"` // "reinstall" when that would solve the error
	Busy  bool    `json:"busy"`
	Pick  string  `json:"pick,omitempty"` // the version this was about
	stop  context.CancelFunc
}

type record struct{ Digest, Label, ID string } // what was last put into a sandbox

type past struct {
	Label string `json:"label"`
	Date  string `json:"date"`
	Size  string `json:"size"`
	URL   string `json:"url"`
	Pick  string `json:"pick"`
	Have  bool   `json:"have,omitempty"`
}

type target struct {
	ID        string `json:"id"`
	Platform  string `json:"platform"`
	Title     string `json:"title,omitempty"`
	Latest    string `json:"latest"`
	Installed string `json:"installed,omitempty"`
	Status    string `json:"status"` // new, current, update, held, web
	Size      string `json:"size,omitempty"`
	Date      string `json:"date,omitempty"`
	Preview   bool   `json:"preview,omitempty"`
	Note      string `json:"note,omitempty"`
	URL       string `json:"url,omitempty"`
	Path      string `json:"path,omitempty"`
	Source    string `json:"source,omitempty"`
	Versions  []past `json:"versions,omitempty"`
	Job       *job   `json:"job,omitempty"`

	build build
	rels  []ghRelease
	repo  string
}
type app struct {
	Repo    string    `json:"repo"`
	Name    string    `json:"name"`
	Desc    string    `json:"desc"`
	Icon    bool      `json:"icon"`
	Targets []*target `json:"targets"`
}

type settings struct {
	Records map[string]record
	Held    map[string]string // app -> digest of the newer build the user rolled back from
	Hashes  map[string]hashed
	Checked time.Time
}
type hashed struct {
	Size    int64
	Mod     time.Time
	Digests map[string]bool // digest -> did it match
}

type launcher struct {
	mu      sync.Mutex
	dir     string
	gh      *github
	droid   *android
	phone   *ios
	client  *http.Client
	set     settings
	found   []found
	jobs    map[string]*job
	problem string
	self    *build

	stateMu sync.Mutex
	droidOn bool
	phoneOn bool
}

func newLauncher(dir, local, roaming string) *launcher {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	c := &http.Client{Transport: t}
	l := &launcher{
		dir: dir, client: c, jobs: map[string]*job{},
		gh:    &github{api: "https://api.github.com", dir: filepath.Join(dir, "cache"), client: &http.Client{Transport: t, Timeout: 40 * time.Second}},
		droid: &android{dir: filepath.Join(dir, "android"), base: "https://dl.google.com/android/repository/", client: c},
		phone: &ios{local: local, roaming: roaming, addr: iosAddr},
	}
	if b, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		json.Unmarshal(b, &l.set)
	}
	if l.set.Records == nil {
		l.set.Records = map[string]record{}
	}
	if l.set.Held == nil {
		l.set.Held = map[string]string{}
	}
	if l.set.Hashes == nil {
		l.set.Hashes = map[string]hashed{}
	}
	return l
}

func (l *launcher) save() { // with l.mu held
	b, _ := json.MarshalIndent(l.set, "", " ")
	writeFile(filepath.Join(l.dir, "state.json"), b)
}

func (l *launcher) check(maxAge time.Duration) {
	l.run("check", func(ctx context.Context, say func(string, float64)) error {
		say("Checking GitHub", -1)
		f, err := l.gh.discover(maxAge)
		var rels []ghRelease
		l.gh.get("/repos/"+owner+"/"+selfRepo+"/releases?per_page=100", "", maxAge, &rels)
		l.mu.Lock()
		defer l.mu.Unlock()
		if len(f) > 0 {
			l.found = f
		}
		l.problem = ""
		if err != nil {
			l.problem = "Couldn't finish the check: " + err.Error() + "."
			if errors.Is(err, errLimited) {
				l.problem = "GitHub allows 60 checks an hour, and they're used up. Next check after " + l.gh.limited.Local().Format("15:04") + "."
			}
			if len(l.found) > 0 {
				l.problem += " Showing the last known versions."
			}
		} else {
			l.set.Checked = time.Now()
		}
		if b, ok := newest(rels, "")["windows"]; ok && b.File == selfFile && newer(b.Label, version) {
			l.self = &b
		}
		l.save()
		return nil
	})
}

func newer(a, b string) bool {
	var x, y [4]int
	fmt.Sscanf(strings.ReplaceAll(a, ".", " "), "%d %d %d %d", &x[0], &x[1], &x[2], &x[3])
	fmt.Sscanf(strings.ReplaceAll(b, ".", " "), "%d %d %d %d", &y[0], &y[1], &y[2], &y[3])
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// same compares a file with a digest, reading a big program only once per version of it.
// Called with l.mu held.
func (l *launcher) same(path string, st os.FileInfo, digest string) bool {
	h, ok := l.set.Hashes[path]
	if !ok || h.Size != st.Size() || !h.Mod.Equal(st.ModTime()) {
		h = hashed{Size: st.Size(), Mod: st.ModTime(), Digests: map[string]bool{}}
	}
	if v, ok := h.Digests[digest]; ok {
		return v
	}
	v := matches(path, digest)
	h.Digests[digest] = v
	l.set.Hashes[path] = h
	return v
}

func (l *launcher) ownFile(repo, file string) string { return filepath.Join(l.dir, "apps", repo, file) }

// inspect fills in what is installed. The program file itself is compared with GitHub's
// checksums, so an app that updated itself is recognised too.
func (l *launcher) inspect(t *target) {
	b := t.build
	t.Status = "new"
	switch t.Platform {
	case "web":
		t.Status, t.URL = "web", b.URL
	case "android", "ios":
		if t.Platform == "android" && !l.droid.ready() || t.Platform == "ios" && !l.phone.phone() {
			return
		}
		if r, ok := l.set.Records[t.ID]; ok {
			t.Installed, t.Status = r.Label, "current"
			if r.Digest != b.Digest {
				t.Status = "update"
			}
		}
	case "windows":
		if z := catalog[t.repo].Zip; z != nil {
			v, err := os.ReadFile(filepath.Join(l.phone.local, filepath.FromSlash(z.Dir), z.Version))
			if err != nil {
				return
			}
			t.Installed, t.Status = strings.TrimSpace(string(v)), "current"
			t.Path = filepath.Join(l.phone.local, filepath.FromSlash(z.Dir))
			if newer(b.Label, t.Installed) {
				t.Status = "update"
			}
			return
		}
		path := findCopy(l.ownFile(t.repo, b.File), b.File, userFolders())
		st, err := os.Stat(path)
		if path == "" || err != nil {
			return
		}
		t.Path = path
		if l.same(path, st, b.Digest) {
			t.Installed, t.Status = b.Label, "current"
			return
		}
		t.Installed, t.Status = "other build", "update"
		for _, r := range t.rels {
			for _, a := range r.Assets {
				if a.Size == st.Size() && a.Digest != "" && l.same(path, st, a.Digest) {
					t.Installed = label(r, a)
				}
			}
		}
	}
}

var platformOrder = map[string]int{"windows": 0, "android": 1, "ios": 2, "web": 3}

// apps lists everything, with l.mu held.
func (l *launcher) apps() []*app {
	out := []*app{}
	for _, f := range l.found {
		e := catalog[f.Repo.Name]
		a := &app{Repo: f.Repo.Name, Name: e.Name, Desc: e.Desc, Icon: hasIcon(f.Repo.Name)}
		if a.Name == "" {
			a.Name = strings.ReplaceAll(f.Repo.Name, "-", " ")
		}
		if a.Desc == "" {
			a.Desc = f.Repo.Description
		}
		for p, b := range f.Builds {
			t := &target{ID: f.Repo.Name + "/" + p, Platform: p, Title: e.Titles[p], Latest: b.Label, Preview: b.Preview,
				Note: e.Notes[p], build: b, rels: f.Rels, repo: f.Repo.Name}
			if b.Size > 0 {
				t.Size, t.Date = bytes(b.Size), day(b.Date)
			}
			t.URL = b.URL
			l.inspect(t)
			// Rolling back is a choice, so that one newer build is not offered again. The next one is.
			if t.Status == "update" && b.Digest != "" && l.set.Held[t.ID] == b.Digest {
				t.Status = "held"
			}
			if p == "ios" {
				t.Source = source(t.repo, f.Rels)
			}
			for _, v := range history(f.Rels, b.File) {
				t.Versions = append(t.Versions, past{v.Label, day(v.Date), bytes(v.Size), v.URL, v.URL, t.Installed == v.Label})
			}
			if j := l.jobs[t.ID]; j != nil {
				c := *j
				t.Job = &c
			}
			a.Targets = append(a.Targets, t)
		}
		sort.Slice(a.Targets, func(i, j int) bool {
			return platformOrder[a.Targets[i].Platform] < platformOrder[a.Targets[j].Platform]
		})
		out = append(out, a)
	}
	return out
}

func (l *launcher) target(id string) *target {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, a := range l.apps() {
		for _, t := range a.Targets {
			if t.ID == id {
				return t
			}
		}
	}
	return nil
}

// run does work in the background under a name. A second request for the same name is ignored.
func (l *launcher) run(name string, work func(context.Context, func(string, float64)) error) bool {
	l.mu.Lock()
	if j := l.jobs[name]; j != nil && j.Busy {
		l.mu.Unlock()
		return false
	}
	ctx, stop := context.WithCancel(context.Background())
	j := &job{Text: "Starting", Part: -1, Busy: true, stop: stop}
	l.jobs[name] = j
	l.mu.Unlock()
	go func() {
		defer stop()
		err := work(ctx, func(text string, part float64) {
			l.mu.Lock()
			j.Text, j.Part = text, part
			l.mu.Unlock()
		})
		l.mu.Lock()
		defer l.mu.Unlock()
		j.Busy = false
		if err == nil || errors.Is(err, errStopped) || ctx.Err() != nil {
			delete(l.jobs, name)
			return
		}
		j.Error = strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + "."
		if errors.Is(err, errSignature) || errors.Is(err, errOlder) {
			j.Fix = "reinstall"
		}
	}()
	return true
}

func (l *launcher) cancel(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if j := l.jobs[name]; j != nil {
		if j.Busy {
			j.Text = "Stopping"
			j.stop()
		} else {
			delete(l.jobs, name)
		}
	}
}

func (l *launcher) act(id, action, pick string) error {
	t := l.target(id)
	if t == nil {
		return errors.New("that app is no longer listed")
	}
	if action != "open" && action != "update" && action != "reinstall" {
		return errors.New("unknown action")
	}
	newest := t.build
	if pick != "" && pick != newest.URL {
		if action == "open" {
			return errors.New("choose to install that version first")
		}
		ok := false
		for _, v := range history(t.rels, newest.File) {
			if v.URL == pick {
				t.build, ok = v, true
			}
		}
		if !ok {
			return errors.New("that version is no longer published")
		}
	}
	began := l.run(id, func(ctx context.Context, say func(string, float64)) error {
		if err := l.do(ctx, t, action, say); err != nil {
			return err
		}
		if action == "open" {
			return nil
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.set.Held, id)
		if t.build.URL != newest.URL {
			l.set.Held[id] = newest.Digest
		}
		l.save()
		return nil
	})
	if began {
		l.mu.Lock()
		if j := l.jobs[id]; j != nil {
			j.Pick = pick
		}
		l.mu.Unlock()
	}
	return nil
}

func (l *launcher) do(ctx context.Context, t *target, action string, say func(string, float64)) error {
	switch t.Platform {
	case "windows":
		if action != "open" || t.Path == "" {
			if err := l.fetchWindows(ctx, t, say); err != nil {
				return err
			}
		}
		if action != "open" || t.Path == "" {
			return nil // updated, or its own installer has taken over
		}
		say("Opening", -1)
		if z := catalog[t.repo].Zip; z != nil {
			return start(filepath.Join(t.Path, filepath.FromSlash(z.Run[0])), t.Path, z.Run[1:]...)
		}
		return start(t.Path, filepath.Dir(t.Path))
	case "android", "ios":
		return l.phoneApp(ctx, t, action, say)
	}
	return nil // web apps open inside the window
}

func (l *launcher) progress(say func(string, float64), what string) func(int64, int64) {
	return func(d, n int64) { say(fmt.Sprintf("%s, %s of %s", what, bytes(d), bytes(n)), float64(d)/float64(n)) }
}

func (l *launcher) fetchWindows(ctx context.Context, t *target, say func(string, float64)) error {
	b := t.build
	if z := catalog[t.repo].Zip; z != nil {
		file := filepath.Join(l.dir, "downloads", b.File)
		if err := download(ctx, l.client, b.URL, file, b.Size, b.Digest, l.progress(say, "Downloading")); err != nil {
			return err
		}
		defer os.Remove(file)
		dir := filepath.Join(l.dir, "setup", t.repo)
		os.RemoveAll(dir)
		if err := unzip(ctx, file, dir, func(int64, int64) {}); err != nil {
			return err
		}
		say("Finish in the installer window", -1)
		t.Path = ""
		return runScript(ctx, filepath.Join(dir, filepath.FromSlash(z.Installer)))
	}
	dest := t.Path // an app already on the Desktop or in Downloads is updated where it is
	if dest == "" {
		dest = l.ownFile(t.repo, b.File)
	}
	if err := download(ctx, l.client, b.URL, dest, b.Size, b.Digest, l.progress(say, "Downloading")); err != nil {
		return err
	}
	t.Path = dest
	return nil
}

func (l *launcher) phoneApp(ctx context.Context, t *target, action string, say func(string, float64)) error {
	droid := t.Platform == "android"
	var err error
	if droid {
		err = l.droid.boot(ctx, say)
	} else {
		err = l.phone.boot(ctx, say)
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	rec, have := l.set.Records[t.ID]
	l.mu.Unlock()
	if have && action == "open" {
		if droid {
			have = l.droid.has(ctx, rec.ID)
		} else if yes, known := l.phone.has(ctx, rec.ID); known {
			have = yes
		}
	}
	if !have || action != "open" {
		b := t.build
		file := filepath.Join(l.dir, "downloads", t.repo+strings.ToLower(filepath.Ext(b.File)))
		if err := download(ctx, l.client, b.URL, file, b.Size, b.Digest, l.progress(say, "Downloading")); err != nil {
			return err
		}
		defer os.Remove(file)
		say("Installing in the sandbox", -1)
		if droid {
			if rec.ID, err = apkPackage(file); err == nil {
				err = l.droid.install(ctx, file, rec.ID, action == "reinstall")
			}
		} else if rec.ID, err = ipaBundle(file); err == nil {
			err = l.phone.install(ctx, file)
		}
		if err != nil {
			return err
		}
		rec.Digest, rec.Label = b.Digest, b.Label
		l.mu.Lock()
		l.set.Records[t.ID] = rec
		l.save()
		l.mu.Unlock()
	}
	if action != "open" {
		return nil
	}
	say("Opening", -1)
	if droid {
		return l.droid.launch(ctx, rec.ID)
	}
	return l.phone.launch(ctx, rec.ID)
}

// updateAll goes through everything out of date, one at a time. Each app keeps its own error.
func (l *launcher) updateAll() {
	l.run("all", func(ctx context.Context, say func(string, float64)) error {
		l.mu.Lock()
		var ids []string
		for _, a := range l.apps() {
			for _, t := range a.Targets {
				if t.Status == "update" {
					ids = append(ids, t.ID)
				}
			}
		}
		l.mu.Unlock()
		for i, id := range ids {
			say(fmt.Sprintf("Updating %d of %d", i+1, len(ids)), float64(i)/float64(len(ids)))
			l.act(id, "update", "")
			for l.busy(id) {
				select {
				case <-ctx.Done():
					l.cancel(id)
					return errStopped
				case <-time.After(300 * time.Millisecond):
				}
			}
		}
		return nil
	})
}

func (l *launcher) busy(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	j := l.jobs[name]
	return j != nil && j.Busy
}

func (l *launcher) sandbox(which, action string) error {
	switch which + " " + action {
	case "android setup":
		l.run("android", l.droid.setup)
	case "android start":
		l.run("android", l.droid.boot)
	case "android stop":
		l.run("android", func(_ context.Context, say func(string, float64)) error {
			say("Shutting down", -1)
			return l.droid.stop()
		})
	case "android hypervisor":
		l.run("android", func(_ context.Context, say func(string, float64)) error {
			say("Waiting for Windows", -1)
			return enableHypervisor()
		})
	case "android delete":
		l.run("android", func(_ context.Context, say func(string, float64)) error {
			say("Deleting", -1)
			if listening(consolePort) {
				if err := l.droid.stop(); err != nil {
					return err
				}
			}
			l.droid.command(context.Background(), l.droid.sdk("platform-tools", exe("adb")), "kill-server").Run()
			time.Sleep(time.Second)
			os.Remove(filepath.Join(l.droid.dir, "ready"))
			err := os.RemoveAll(l.droid.dir)
			l.mu.Lock()
			defer l.mu.Unlock()
			for id := range l.set.Records {
				if strings.HasSuffix(id, "/android") {
					delete(l.set.Records, id)
				}
			}
			l.save()
			if err != nil {
				return errors.New("some sandbox files are still in use. Try again in a minute")
			}
			return nil
		})
	case "ios get":
		return openLink(iosPage)
	case "ios make":
		return l.phone.open()
	case "ios start":
		l.run("ios", l.phone.boot)
	case "ios stop":
		l.run("ios", func(_ context.Context, say func(string, float64)) error {
			say("Shutting down", -1)
			return l.phone.stop()
		})
	default:
		return errors.New("unknown action")
	}
	return nil
}

// watch keeps an eye on the two phones, so the window can poll without waiting for them.
func (l *launcher) watch() {
	for {
		d, p := l.droid.running(), l.phone.running()
		l.stateMu.Lock()
		l.droidOn, l.phoneOn = d, p
		l.stateMu.Unlock()
		time.Sleep(4 * time.Second)
	}
}

func (l *launcher) updateSelf() error {
	l.mu.Lock()
	b := l.self
	l.mu.Unlock()
	me, err := os.Executable()
	if b == nil || err != nil {
		return errors.New("no update to install")
	}
	l.run("self", func(ctx context.Context, say func(string, float64)) error {
		if err := download(ctx, l.client, b.URL, me, b.Size, b.Digest, l.progress(say, "Updating the launcher")); err != nil {
			return err
		}
		if err := start(me, filepath.Dir(me), "--after", fmt.Sprint(os.Getpid())); err != nil {
			return err
		}
		quit()
		return nil
	})
	return nil
}
