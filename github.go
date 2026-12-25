package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ghRepo struct {
	Name, Description, Homepage string
	Fork, Archived              bool
	HasPages                    bool   `json:"has_pages"`
	PushedAt                    string `json:"pushed_at"`
	HTMLURL                     string `json:"html_url"`
}
type ghAsset struct {
	Name      string
	Size      int64
	Digest    string
	URL       string    `json:"browser_download_url"`
	UpdatedAt time.Time `json:"updated_at"`
}
type ghRelease struct {
	Tag        string `json:"tag_name"`
	Name       string
	Draft      bool
	Prerelease bool
	Assets     []ghAsset
}
type ghFile struct {
	Name, Type, Sha string
	Size            int64
	URL             string `json:"download_url"`
}

// build is one downloadable version of one app for one platform.
type build struct {
	File, URL, Digest, Label string
	Size                     int64
	Date                     time.Time
	Preview                  bool
}

type github struct {
	api     string
	dir     string
	client  *http.Client
	limited time.Time // GitHub answers again after this
}

type cached struct {
	URL, ETag, Mark string
	Fetched         time.Time
	Missing         bool
	Body            json.RawMessage
}

var errLimited = errors.New("GitHub's hourly limit is used up")

func (g *github) file(path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(g.dir, hex.EncodeToString(sum[:10])+".json")
}

func (g *github) cached(path string) (c cached, ok bool) {
	b, err := os.ReadFile(g.file(path))
	ok = err == nil && json.Unmarshal(b, &c) == nil && c.URL == path
	return
}

// get returns a GitHub API answer. A stored answer is used while it is younger than maxAge and was
// made for the same mark. When GitHub can't be reached, the stored answer comes with the error.
func (g *github) get(path, mark string, maxAge time.Duration, out any) error {
	c, have := g.cached(path)
	var err error
	if !have || c.Mark != mark || time.Since(c.Fetched) > maxAge {
		err = g.fetch(path, mark, &c, have)
		if err != nil && !have {
			return err
		}
	}
	if c.Missing {
		return err
	}
	if e := json.Unmarshal(c.Body, out); e != nil {
		return e
	}
	return err
}

func (g *github) fetch(path, mark string, c *cached, have bool) error {
	if time.Now().Before(g.limited) {
		return errLimited
	}
	req, _ := http.NewRequest("GET", g.api+path, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "NB6-Launcher")
	if have && c.ETag != "" {
		req.Header.Set("If-None-Match", c.ETag)
	}
	res, err := g.client.Do(req)
	if err != nil {
		return errors.New("can't reach GitHub")
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 304 && have:
	case res.StatusCode == 404:
		*c = cached{URL: path, Missing: true}
	case res.StatusCode == 200:
		body, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		if err != nil || !json.Valid(body) {
			return errors.New("GitHub's answer was cut short")
		}
		*c = cached{URL: path, ETag: res.Header.Get("ETag"), Body: body}
	case res.StatusCode == 403 || res.StatusCode == 429:
		if res.Header.Get("X-RateLimit-Remaining") == "0" || res.StatusCode == 429 {
			g.limited = time.Now().Add(10 * time.Minute)
			if n, e := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); e == nil {
				g.limited = time.Unix(n, 0)
			}
			return errLimited
		}
		return errors.New("GitHub refused the request")
	default:
		return fmt.Errorf("GitHub answered %d", res.StatusCode)
	}
	c.Mark, c.Fetched = mark, time.Now()
	b, _ := json.Marshal(c)
	return writeFile(g.file(path), b)
}

var skipFile = regexp.MustCompile(`(?i)linux|macos|darwin|arm64|aarch64|uninstall|selftest`)

func platformOf(name string) string {
	if skipFile.MatchString(name) {
		return ""
	}
	return map[string]string{".exe": "windows", ".apk": "android", ".ipa": "ios"}[strings.ToLower(filepath.Ext(name))]
}

// newest picks each platform's latest build. Previews count only where nothing else exists.
func newest(rels []ghRelease, zip string) map[string]build {
	out := map[string]build{}
	for _, r := range rels {
		if r.Draft {
			continue
		}
		for _, a := range r.Assets {
			p := platformOf(a.Name)
			if zip != "" && a.Name == zip {
				p = "windows"
			}
			if p == "" {
				continue
			}
			b := build{File: a.Name, URL: a.URL, Digest: a.Digest, Size: a.Size, Date: a.UpdatedAt, Preview: r.Prerelease, Label: label(r, a)}
			old, ok := out[p]
			if !ok || old.Preview && !b.Preview || old.Preview == b.Preview && b.Date.After(old.Date) {
				out[p] = b
			}
		}
	}
	return out
}

var (
	dotted  = regexp.MustCompile(`\d+(?:\.\d+)+`)
	buildNo = regexp.MustCompile(`(?i)(?:\bbuild[- ]|-b)(\d+)`)
)

// history lists every published build of one file, newest first.
func history(rels []ghRelease, file string) []build {
	out := []build{}
	for _, r := range rels {
		for _, a := range r.Assets {
			if a.Name == file && !r.Draft {
				out = append(out, build{File: a.Name, URL: a.URL, Digest: a.Digest, Size: a.Size, Date: a.UpdatedAt, Preview: r.Prerelease, Label: label(r, a)})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.After(out[j].Date) })
	return out
}

// source finds the address SideStore and AltStore subscribe to.
func source(repo string, rels []ghRelease) string {
	if s := catalog[repo].Source; s != "" {
		return s
	}
	for _, r := range rels {
		for _, a := range r.Assets {
			if a.Name == "source.json" && !r.Draft && !r.Prerelease {
				return "https://github.com/" + owner + "/" + repo + "/releases/latest/download/source.json"
			}
		}
	}
	return ""
}

func label(r ghRelease, a ghAsset) string {
	for _, s := range []string{r.Tag, r.Name} {
		v, n := dotted.FindString(s), buildNo.FindStringSubmatch(s)
		switch {
		case v != "" && n != nil:
			return v + " (" + n[1] + ")"
		case v != "":
			return v
		case n != nil:
			return "build " + n[1]
		}
	}
	return day(a.UpdatedAt)
}

func day(t time.Time) string {
	if t.IsZero() {
		return "latest"
	}
	return t.Local().Format("2 Jan 2006")
}

type found struct {
	Repo   ghRepo
	Builds map[string]build
	Rels   []ghRelease
}

// discover reads every public repo and returns the ones that hold an app.
func (g *github) discover(maxAge time.Duration) ([]found, error) {
	var repos []ghRepo
	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	err := g.get("/users/"+owner+"/repos?per_page=100&sort=pushed", "", maxAge, &repos)
	note(err)
	if len(repos) == 0 {
		return nil, err
	}
	var out []found
	for _, r := range repos {
		e := catalog[r.Name]
		if r.Fork || r.Archived || e.Hide {
			continue
		}
		zip := ""
		if e.Zip != nil {
			zip = e.Zip.Asset
		}
		path := "/repos/" + owner + "/" + r.Name + "/releases?per_page=100"
		// A repo that never published an app is looked at again after a push, or once a day.
		age := 24 * time.Hour
		var rels []ghRelease
		if c, ok := g.cached(path); ok && !c.Missing && json.Unmarshal(c.Body, &rels) == nil && len(newest(rels, zip)) > 0 {
			age = maxAge
		}
		rels = nil
		note(g.get(path, r.PushedAt, age, &rels))
		builds := newest(rels, zip)
		if len(builds) == 0 || !releasedEverywhere(rels) {
			// Some repos keep the program itself in the root folder.
			var files []ghFile
			note(g.get("/repos/"+owner+"/"+r.Name+"/contents/", r.PushedAt, 7*24*time.Hour, &files))
			for _, f := range files {
				p := platformOf(f.Name)
				if _, have := builds[p]; p == "" || have || f.Type != "file" {
					continue
				}
				b := build{File: f.Name, URL: f.URL, Digest: "git:" + f.Sha, Size: f.Size}
				var commits []struct {
					Commit struct{ Committer struct{ Date time.Time } }
				}
				note(g.get("/repos/"+owner+"/"+r.Name+"/commits?per_page=1&path="+url.QueryEscape(f.Name), r.PushedAt, 7*24*time.Hour, &commits))
				if len(commits) > 0 {
					b.Date = commits[0].Commit.Committer.Date
				}
				b.Label = day(b.Date)
				builds[p] = b
			}
		}
		if len(builds) == 0 && (r.HasPages || e.Web != "") || e.Web != "" {
			u := e.Web
			if u == "" {
				u = "https://" + strings.ToLower(owner) + ".github.io/" + r.Name + "/"
			}
			builds["web"] = build{URL: u, Label: "online"}
		}
		if len(builds) > 0 {
			out = append(out, found{r, builds, rels})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Repo.PushedAt > out[j].Repo.PushedAt })
	return out, firstErr
}

// releasedEverywhere: with releases in use, files left in the root folder are old copies.
func releasedEverywhere(rels []ghRelease) bool { return len(rels) > 0 }
