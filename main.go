package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type instance struct{ Host, Key string }

func main() {
	quiet := flag.Bool("quiet", false, "check once and open the window only when something needs an update")
	after := flag.Int("after", 0, "wait for this process to close first")
	list := flag.Bool("list", false, "print every app and its versions, then exit")
	serve := flag.Bool("serve", false, "run without a window and print the address")
	flag.Parse()

	local, roaming := os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA")
	if local == "" {
		home, _ := os.UserHomeDir()
		local, roaming = filepath.Join(home, ".local", "share"), filepath.Join(home, ".config")
	}
	dir := filepath.Join(local, "NB6Launcher")
	if *after > 0 {
		waitFor(*after)
	}
	if me, err := os.Executable(); err == nil {
		go func() { time.Sleep(3 * time.Second); os.Remove(me + ".old") }()
	}
	l := newLauncher(dir, local, roaming)
	if *list {
		l.check(time.Minute)
		for l.busy("check") {
			time.Sleep(50 * time.Millisecond)
		}
		l.mu.Lock()
		for _, a := range l.apps() {
			for _, t := range a.Targets {
				fmt.Printf("%-22s %-8s %-18s have: %-14s %-8s %s\n", a.Name, t.Platform, t.Latest, t.Installed, t.Status, t.Size)
			}
		}
		if l.problem != "" {
			fmt.Println(l.problem)
		}
		l.mu.Unlock()
		return
	}
	mark := filepath.Join(dir, "running.json")
	if !*serve && wake(mark) {
		return
	}
	l.check(30 * time.Minute)
	if *quiet {
		for l.busy("check") {
			time.Sleep(100 * time.Millisecond)
		}
		if n, _ := l.state()["updates"].(int); n == 0 {
			return
		}
	}
	ln, key, err := l.serve()
	if err != nil {
		complain("The launcher could not start: " + err.Error())
		return
	}
	go l.watch()
	go func() {
		for range time.Tick(time.Hour) {
			l.check(30 * time.Minute)
		}
	}()
	address := "http://" + ln.Addr().String() + "/?key=" + key
	if *serve {
		fmt.Println(address)
		select {}
	}
	b, _ := json.Marshal(instance{ln.Addr().String(), key})
	writeFile(mark, b)
	defer os.Remove(mark)
	window(address, filepath.Join(dir, "window"))
}

// wake brings an open launcher to the front and reports whether there was one.
func wake(mark string) bool {
	var i instance
	b, err := os.ReadFile(mark)
	if err != nil || json.Unmarshal(b, &i) != nil || !strings.HasPrefix(i.Host, "127.0.0.1:") {
		return false
	}
	allowFocus()
	req, _ := http.NewRequest("POST", "http://"+i.Host+"/api/focus", strings.NewReader("{}"))
	req.Header.Set("X-Key", i.Key)
	c := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}
	res, err := c.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == 200
}
