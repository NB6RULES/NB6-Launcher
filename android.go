package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// android is a private phone made from Google's own emulator. Everything it needs sits in one
// folder, and it uses its own ports, so it never meets an Android Studio on the same PC.
type android struct {
	dir    string
	base   string // Google's package repository
	client *http.Client
	start  sync.Mutex
}

const (
	avdName     = "NB6"
	consolePort = "5584"
	adbPort     = "5138"
	serial      = "emulator-" + consolePort
	wantImage   = "system-images;android-35;google_apis;x86_64"
)

type sdkPackage struct {
	Path    string `xml:"path,attr"`
	Version struct {
		Major   int  `xml:"major"`
		Minor   int  `xml:"minor"`
		Micro   int  `xml:"micro"`
		Preview *int `xml:"preview"`
	} `xml:"revision"`
	Channel struct {
		Ref string `xml:"ref,attr"`
	} `xml:"channelRef"`
	License struct {
		Ref string `xml:"ref,attr"`
	} `xml:"uses-license"`
	Archives []struct {
		OS       string `xml:"host-os"`
		Arch     string `xml:"host-arch"`
		Complete struct {
			Size     int64  `xml:"size"`
			Checksum string `xml:"checksum"`
			URL      string `xml:"url"`
		} `xml:"complete"`
	} `xml:"archives>archive"`
}
type sdkIndex struct {
	Licenses []struct {
		ID   string `xml:"id,attr"`
		Text string `xml:",chardata"`
	} `xml:"license"`
	Channels []struct {
		ID   string `xml:"id,attr"`
		Name string `xml:",chardata"`
	} `xml:"channel"`
	Packages []sdkPackage `xml:"remotePackage"`
}
type sdkPart struct {
	Name, URL, SHA1, License, Into string
	Size                           int64
}

func (x sdkIndex) part(path, name, into, base string) (sdkPart, error) {
	stable := map[string]bool{"": true}
	for _, c := range x.Channels {
		if strings.TrimSpace(c.Name) == "stable" {
			stable[c.ID] = true
		}
	}
	var best *sdkPackage
	var out sdkPart
	rank := func(p *sdkPackage) int { return p.Version.Major*1000000 + p.Version.Minor*1000 + p.Version.Micro }
	for i := range x.Packages {
		p := &x.Packages[i]
		if p.Path != path || p.Version.Preview != nil || !stable[p.Channel.Ref] || best != nil && rank(p) <= rank(best) {
			continue
		}
		for _, a := range p.Archives {
			if (a.OS == "" || a.OS == "windows") && (a.Arch == "" || a.Arch == "x64") {
				best = p
				out = sdkPart{name, base + a.Complete.URL, strings.TrimSpace(a.Complete.Checksum), p.License.Ref, into, a.Complete.Size}
				break
			}
		}
	}
	if best == nil || out.SHA1 == "" {
		return out, fmt.Errorf("Google's package list has no %s for this PC", name)
	}
	return out, nil
}

// parts reads Google's package lists: what to download, and the licence that goes with it.
func (a *android) parts(ctx context.Context) ([]sdkPart, string, error) {
	read := func(file string, x *sdkIndex) error {
		req, _ := http.NewRequestWithContext(ctx, "GET", a.base+file, nil)
		res, err := a.client.Do(req)
		if err != nil {
			return errors.New("can't reach Google's download server")
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("Google's download server answered %d", res.StatusCode)
		}
		if xml.NewDecoder(res.Body).Decode(x) != nil {
			return errors.New("Google's package list can't be read")
		}
		return nil
	}
	var tools, images sdkIndex
	const imageDir = "sys-img/google_apis/"
	if err := read("repository2-3.xml", &tools); err != nil {
		return nil, "", err
	}
	if err := read(imageDir+"sys-img2-3.xml", &images); err != nil {
		return nil, "", err
	}
	var parts []sdkPart
	for _, w := range []struct {
		x                      sdkIndex
		path, name, into, base string
	}{
		{tools, "platform-tools", "phone tools", "", a.base},
		{tools, "emulator", "emulator", "", a.base},
		{images, wantImage, "Android 15", "system-images/android-35/google_apis", a.base + imageDir},
	} {
		p, err := w.x.part(w.path, w.name, w.into, w.base)
		if err != nil {
			return nil, "", err
		}
		parts = append(parts, p)
	}
	texts, seen := []string{}, map[string]bool{}
	for _, p := range parts {
		for _, l := range append(tools.Licenses, images.Licenses...) {
			if l.ID == p.License && !seen[l.ID] {
				seen[l.ID] = true
				texts = append(texts, strings.TrimSpace(l.Text))
			}
		}
	}
	if len(texts) == 0 {
		return nil, "", errors.New("Google's package list came without its licence")
	}
	return parts, strings.Join(texts, "\n\n"), nil
}

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}
func (a *android) sdk(p ...string) string {
	return filepath.Join(append([]string{a.dir, "sdk"}, p...)...)
}
func (a *android) ready() bool {
	_, err := os.Stat(filepath.Join(a.dir, "ready"))
	return err == nil
}

func (a *android) setup(ctx context.Context, say func(string, float64)) error {
	parts, _, err := a.parts(ctx)
	if err != nil {
		return err
	}
	var total, before int64
	for _, p := range parts {
		total += p.Size
	}
	if free := freeSpace(a.dir); free >= 0 && free < 16e9 {
		return fmt.Errorf("the Android sandbox needs 16 GB free, and this drive has %s", bytes(free))
	}
	for _, p := range parts {
		zip := filepath.Join(a.dir, "downloads", p.SHA1+".zip")
		if !matches(zip, "sha1:"+p.SHA1) {
			err := download(ctx, a.client, p.URL, zip, p.Size, "sha1:"+p.SHA1, func(d, _ int64) {
				say(fmt.Sprintf("Downloading %s, %s of %s", p.Name, bytes(before+d), bytes(total)), float64(before+d)/float64(total)*.85)
			})
			if err != nil {
				return err
			}
		}
		before += p.Size
	}
	os.RemoveAll(a.sdk())
	for i, p := range parts {
		zip := filepath.Join(a.dir, "downloads", p.SHA1+".zip")
		err := unzip(ctx, zip, a.sdk(filepath.FromSlash(p.Into)), func(d, t int64) {
			say("Unpacking "+p.Name, .85+(float64(i)+float64(d)/float64(t+1))*.05)
		})
		if err != nil {
			return err
		}
	}
	os.MkdirAll(a.sdk("platforms"), 0o755) // the emulator refuses an SDK without this folder
	if err := a.makePhone(); err != nil {
		return err
	}
	os.RemoveAll(filepath.Join(a.dir, "downloads"))
	return writeFile(filepath.Join(a.dir, "ready"), []byte("1"))
}

func (a *android) makePhone() error {
	avd := filepath.Join(a.dir, "avd", avdName+".avd")
	if _, err := os.Stat(a.sdk("system-images", "android-35", "google_apis", "x86_64", "system.img")); err != nil {
		return errors.New("the Android image is missing files")
	}
	ini := "avd.ini.encoding=UTF-8\npath=" + avd + "\ntarget=android-35\n"
	config := strings.Join([]string{
		"AvdId=" + avdName, "avd.ini.displayname=NB6 sandbox", "avd.ini.encoding=UTF-8",
		"PlayStore.enabled=false", "abi.type=x86_64", "hw.cpu.arch=x86_64", "hw.cpu.ncore=4",
		"hw.ramSize=3072", "vm.heapSize=256", "disk.dataPartition.size=6G", "fastboot.forceColdBoot=no",
		"hw.gpu.enabled=yes", "hw.gpu.mode=auto", "hw.keyboard=yes", "hw.mainKeys=no", "hw.gps=yes",
		"hw.battery=yes", "hw.accelerometer=yes", "hw.gyroscope=yes", "hw.audioInput=yes",
		"hw.camera.front=emulated", "hw.camera.back=emulated", "hw.sdCard=no",
		"hw.lcd.width=1080", "hw.lcd.height=2400", "hw.lcd.density=420", "hw.initialOrientation=portrait",
		"image.sysdir.1=" + strings.Join([]string{"system-images", "android-35", "google_apis", "x86_64", ""}, string(filepath.Separator)),
		"tag.id=google_apis", "tag.display=Google APIs", "target=android-35", "",
	}, "\n")
	if err := writeFile(filepath.Join(avd, "config.ini"), []byte(config)); err != nil {
		return err
	}
	return writeFile(filepath.Join(a.dir, "avd", avdName+".ini"), []byte(ini))
}

func (a *android) command(ctx context.Context, tool string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, tool, args...)
	home := filepath.Join(a.dir, "home")
	os.MkdirAll(home, 0o755)
	c.Env = append(os.Environ(),
		"ANDROID_HOME="+a.sdk(), "ANDROID_SDK_ROOT="+a.sdk(), "ANDROID_AVD_HOME="+filepath.Join(a.dir, "avd"),
		"ANDROID_USER_HOME="+home, "ANDROID_EMULATOR_HOME="+home, "ANDROID_ADB_SERVER_PORT="+adbPort)
	hide(c)
	return c
}

func (a *android) adb(ctx context.Context, args ...string) (string, error) {
	out, err := a.command(ctx, a.sdk("platform-tools", exe("adb")), append([]string{"-s", serial}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (a *android) running() bool {
	if !a.ready() {
		return false
	}
	if !listening(consolePort) { // cheap, so the window can ask often
		return false
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	out, _ := a.adb(ctx, "shell", "getprop", "sys.boot_completed")
	return out == "1"
}

// accelerated says whether Windows lets the emulator use the processor's virtualisation.
func (a *android) accelerated() (bool, string) {
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	out, err := a.command(ctx, a.sdk("emulator", exe("emulator")), "-accel-check").CombinedOutput()
	return err == nil, strings.TrimSpace(string(out))
}

var errHypervisor = errors.New("Windows Hypervisor Platform is off. Turn it on under Sandboxes, then restart the PC")

func (a *android) boot(ctx context.Context, say func(string, float64)) error {
	a.start.Lock()
	defer a.start.Unlock()
	if !a.ready() {
		return errors.New("set up the Android sandbox first")
	}
	if a.running() {
		return nil
	}
	var exited chan error
	if !listening(consolePort) {
		say("Checking the PC", -1)
		if ok, _ := a.accelerated(); !ok {
			return errHypervisor
		}
		// Not tied to ctx: the phone stays open when the launcher closes.
		c := a.command(context.Background(), a.sdk("emulator", exe("emulator")), "-avd", avdName, "-port", consolePort, "-no-boot-anim")
		log, err := os.Create(filepath.Join(a.dir, "emulator.log"))
		if err != nil {
			return err
		}
		defer log.Close()
		c.Stdout, c.Stderr = log, log
		if err := c.Start(); err != nil {
			return errors.New("the Android emulator would not start")
		}
		exited = make(chan error, 1)
		go func() { exited <- c.Wait() }()
	}
	begun := time.Now()
	for time.Since(begun) < 6*time.Minute {
		say(fmt.Sprintf("Starting Android, %d s", int(time.Since(begun).Seconds())), -1)
		select {
		case <-ctx.Done():
			return errStopped
		case <-exited:
			return errors.New("the Android emulator closed while starting. Its log is android\\emulator.log in the launcher's data folder")
		case <-time.After(time.Second):
		}
		if a.running() {
			return nil
		}
	}
	return errors.New("Android did not finish starting within 6 minutes")
}

func (a *android) stop() error {
	ctx, stop := context.WithTimeout(context.Background(), 40*time.Second)
	defer stop()
	if _, err := a.adb(ctx, "emu", "kill"); err != nil {
		return errors.New("Android did not answer. Close its window instead")
	}
	for listening(consolePort) && ctx.Err() == nil {
		time.Sleep(300 * time.Millisecond)
	}
	return nil
}

var errOlder = errors.New("Android won't put an older version over a newer one")
var errSignature = errors.New("the copy in the sandbox was signed with a different key, so Android won't update it")

func (a *android) install(ctx context.Context, apk, id string, clean bool) error {
	if clean {
		a.adb(ctx, "uninstall", id)
	}
	out, err := a.adb(ctx, "install", "-r", "-d", "-g", apk)
	switch {
	case strings.Contains(out, "UPDATE_INCOMPATIBLE"):
		return errSignature
	case strings.Contains(out, "VERSION_DOWNGRADE"):
		return errOlder
	case strings.Contains(out, "NO_MATCHING_ABIS"):
		return errors.New("this APK has no version for a PC processor")
	case strings.Contains(out, "INSUFFICIENT_STORAGE"):
		return errors.New("the sandbox is full")
	case err != nil || !strings.Contains(out, "Success"):
		lines := strings.Split(out, "\n")
		return errors.New("Android refused the app: " + strings.TrimSpace(lines[len(lines)-1]))
	}
	return nil
}

func (a *android) has(ctx context.Context, id string) bool {
	out, err := a.adb(ctx, "shell", "pm", "path", id)
	return err == nil && strings.HasPrefix(out, "package:")
}

func (a *android) launch(ctx context.Context, id string) error {
	out, err := a.adb(ctx, "shell", "monkey", "-p", id, "-c", "android.intent.category.LAUNCHER", "1")
	if err != nil || strings.Contains(out, "No activities found") {
		return errors.New("Android could not open the app")
	}
	return nil
}
