package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ios drives vphone-windows (github.com/atomsprout/vphone-windows), a separate open-source
// program that runs real iOS in a window. The launcher does not include or change it.
type ios struct {
	local, roaming string // %LOCALAPPDATA% and %APPDATA%
	addr           string
	start          sync.Mutex
}

const (
	iosPage  = "https://github.com/atomsprout/vphone-windows/releases/latest"
	iosAddr  = "127.0.0.1:4456"
	iosGuest = 1339
)

func (p *ios) script() string {
	return filepath.Join(p.local, "Programs", "vphone-windows", "vphone.ps1")
}
func (p *ios) installed() bool { _, err := os.Stat(p.script()); return err == nil }

// phone is true once an iPhone has been made: vphone-windows lists its folders in text files.
func (p *ios) phone() bool {
	dirs := []string{filepath.Join(p.local, "vphone-windows", "phone")}
	for _, f := range []string{"vm-folder.txt", "phones.txt"} {
		b, _ := os.ReadFile(filepath.Join(p.roaming, "vphone-windows", f))
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.Trim(l, "\ufeff \r\t"); l != "" {
				dirs = append(dirs, l)
			}
		}
	}
	for _, d := range dirs {
		// nvram.bin and config.plist join Disk.img; a half-made phone lacks some of them.
		whole := true
		for _, f := range []string{"Disk.img", "nvram.bin", "ecid", "config.plist"} {
			if _, err := os.Stat(filepath.Join(d, f)); err != nil {
				whole = false
			}
		}
		if whole {
			return true
		}
	}
	return false
}

// call sends one HTTP request to the control service inside the phone.
func (p *ios) call(ctx context.Context, method, path string, body io.Reader, size int64, kind string) ([]byte, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "tcp", p.addr)
	if err != nil {
		return nil, errors.New("the iPhone isn't running")
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	fmt.Fprintf(c, "CONNECT %d\n", iosGuest)
	r := bufio.NewReader(c)
	if line, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(line, "OK") {
		return nil, errors.New("iOS is still starting")
	}
	fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n", method, path)
	if body != nil {
		fmt.Fprintf(c, "Content-Type: %s\r\nContent-Length: %d\r\n", kind, size)
	}
	io.WriteString(c, "\r\n")
	if body != nil {
		if _, err := io.CopyN(c, body, size); err != nil {
			return nil, errors.New("sending the app to the iPhone failed")
		}
	}
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		return nil, errors.New("the iPhone stopped answering")
	}
	defer res.Body.Close()
	out, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return nil, errors.New("the iPhone stopped answering")
	}
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("the iPhone answered %d: %.200s", res.StatusCode, out)
	}
	return out, nil
}

func (p *ios) rpc(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{"method": method, "params": params, "id": 1})
	out, err := p.call(ctx, "POST", "/v1/rpc", strings.NewReader(string(b)), int64(len(b)), "application/json")
	if err != nil {
		return nil, err
	}
	var r struct{ Result, Error json.RawMessage }
	if json.Unmarshal(out, &r) != nil {
		return nil, errors.New("the iPhone's answer can't be read")
	}
	if len(r.Error) > 0 && string(r.Error) != "null" {
		var e struct{ Message string }
		if json.Unmarshal(r.Error, &e) != nil || e.Message == "" {
			e.Message = string(r.Error)
		}
		return nil, fmt.Errorf("iOS refused: %.200s", e.Message)
	}
	return r.Result, nil
}

func (p *ios) running() bool {
	ctx, stop := context.WithTimeout(context.Background(), 4*time.Second)
	defer stop()
	_, err := p.call(ctx, "GET", "/v1/health", nil, 0, "")
	return err == nil
}

func (p *ios) boot(ctx context.Context, say func(string, float64)) error {
	p.start.Lock()
	defer p.start.Unlock()
	if p.running() {
		return nil
	}
	if !p.installed() || !p.phone() {
		return errors.New("set up the iPhone sandbox first")
	}
	if err := p.open(); err != nil {
		return err
	}
	begun := time.Now()
	for time.Since(begun) < 15*time.Minute {
		say(fmt.Sprintf("Starting iOS, %d s. The first start takes several minutes", int(time.Since(begun).Seconds())), -1)
		select {
		case <-ctx.Done():
			return errStopped
		case <-time.After(2 * time.Second):
		}
		if p.running() {
			return nil
		}
	}
	return errors.New("iOS did not finish starting. Look at the vphone-windows window")
}

// open starts vphone-windows the way its own Start menu shortcut does.
func (p *ios) open() error {
	c := powershell("-NoProfile", "-ExecutionPolicy", "Bypass", "-File", p.script(), "-Gui")
	hide(c)
	if err := c.Start(); err != nil {
		return errors.New("vphone-windows would not start")
	}
	go c.Wait()
	return nil
}

func (p *ios) install(ctx context.Context, ipa string) error {
	f, err := os.Open(ipa)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	guest := "/var/root/Library/Caches/" + filepath.Base(ipa)
	if _, err := p.call(ctx, "PUT", "/v1/files/content?path="+url.QueryEscape(guest), f, st.Size(), "application/octet-stream"); err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	_, err = p.rpc(ctx, "apps.install", map[string]any{"path": guest})
	return err
}

// has reports whether the phone lists the app. known is false when the list can't be read.
func (p *ios) has(ctx context.Context, id string) (yes, known bool) {
	out, err := p.rpc(ctx, "apps.list", nil)
	if err != nil {
		return false, false
	}
	return strings.Contains(string(out), `"`+id+`"`), true
}

func (p *ios) launch(ctx context.Context, id string) error {
	p.rpc(ctx, "screen.unlock", nil) // iOS opens nothing while locked
	select {
	case <-ctx.Done():
		return errStopped
	case <-time.After(2 * time.Second):
	}
	_, err := p.rpc(ctx, "apps.launch", map[string]any{"bundle_id": id})
	return err
}

func (p *ios) stop() error {
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	_, err := p.rpc(ctx, "system.shutdown", map[string]any{"force": true})
	return err
}

func listening(port string) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 300*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
