package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	webview "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const title = "NB6 Launcher"

var (
	user32          = windows.NewLazySystemDLL("user32.dll")
	kernel32        = windows.NewLazySystemDLL("kernel32.dll")
	setWindowText   = user32.NewProc("SetWindowTextW")
	setForeground   = user32.NewProc("SetForegroundWindow")
	showWindow      = user32.NewProc("ShowWindow")
	isIconic        = user32.NewProc("IsIconic")
	allowForeground = user32.NewProc("AllowSetForegroundWindow")
	setDPI          = user32.NewProc("SetProcessDpiAwarenessContext")
	getDPI          = user32.NewProc("GetDpiForSystem")
	postMessage     = user32.NewProc("PostMessageW")
	setAttribute    = windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute")
	memoryStatus    = kernel32.NewProc("GlobalMemoryStatusEx")

	mainWindow atomic.Uintptr
)

func hide(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

// freeSpace answers for a folder that may not exist yet.
func freeSpace(dir string) int64 {
	for {
		if p, err := windows.UTF16PtrFromString(dir); err == nil {
			var n uint64
			if windows.GetDiskFreeSpaceEx(p, &n, nil, nil) == nil {
				return int64(n)
			}
		}
		up := filepath.Dir(dir)
		if up == dir {
			return -1
		}
		dir = up
	}
}

func memoryGB() int {
	var m struct {
		length, load                      uint32
		total, avail, tp, ap, tv, av, ext uint64
	}
	m.length = uint32(unsafe.Sizeof(m))
	if r, _, _ := memoryStatus.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0
	}
	return int((m.total + 1<<29) >> 30)
}

var graphics = sync.OnceValue(func() string {
	const class = `SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}`
	var names []string
	for i := 0; i < 8; i++ {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, class+`\000`+strconv.Itoa(i), registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		if s, _, err := k.GetStringValue("DriverDesc"); err == nil && !strings.Contains(strings.Join(names, "|"), s) {
			names = append(names, s)
		}
		k.Close()
	}
	return strings.Join(names, " + ")
})

var userFolders = sync.OnceValue(func() (out []string) {
	for _, id := range []*windows.KNOWNFOLDERID{windows.FOLDERID_Desktop, windows.FOLDERID_Downloads} {
		if p, err := windows.KnownFolderPath(id, 0); err == nil {
			out = append(out, p)
		}
	}
	return
})

// cleanEnv keeps a program built with PyInstaller from reusing another one's unpacked files.
func cleanEnv() []string {
	return append(os.Environ(), "PYINSTALLER_RESET_ENVIRONMENT=1")
}

func start(path, dir string, args ...string) error {
	c := exec.Command(path, args...)
	c.Dir, c.Env = dir, cleanEnv()
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	if err := c.Start(); err != nil {
		return errors.New("Windows would not start " + filepath.Base(path))
	}
	go c.Wait()
	return nil
}

// runSetup runs an Inno Setup installer the way PhonePad's own Update button does, showing only its
// progress. It is not stopped halfway, because that could leave the app broken.
func runSetup(path string) error {
	c := exec.Command(path, "/SILENT", "/SUPPRESSMSGBOXES", "/NORESTART", "/SP-")
	c.Env = cleanEnv()
	if err := c.Run(); err != nil {
		return errors.New("the installer did not finish. Close the app and try again")
	}
	return nil
}

func powershell(args ...string) *exec.Cmd {
	return exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe"), args...)
}

func shell(verb, file, args string, show int32) error {
	v, _ := windows.UTF16PtrFromString(verb)
	f, _ := windows.UTF16PtrFromString(file)
	a, _ := windows.UTF16PtrFromString(args)
	return windows.ShellExecute(0, v, f, a, nil, show)
}

func openLink(u string) error {
	if !strings.HasPrefix(u, "https://") {
		return errors.New("that link can't be opened")
	}
	return shell("open", u, "", windows.SW_SHOWNORMAL)
}

// enableHypervisor asks Windows, through its own administrator prompt, to turn on the feature
// the Android emulator needs. It takes effect after a restart, which is left to the user.
func enableHypervisor() error {
	dism := filepath.Join(os.Getenv("SystemRoot"), "System32", "dism.exe")
	if shell("runas", dism, "/online /enable-feature /featurename:HypervisorPlatform /all /norestart", windows.SW_SHOWNORMAL) != nil {
		return errors.New("Windows did not get permission to turn it on")
	}
	return nil
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func setSignIn(on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return errors.New("Windows would not save that")
	}
	defer k.Close()
	if !on {
		k.DeleteValue("NB6Launcher")
		return nil
	}
	me, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue("NB6Launcher", `"`+me+`" --quiet`)
}

func signInOn() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue("NB6Launcher")
	return err == nil
}

var lastTitle atomic.Int64

func setTitle(n int) {
	w := mainWindow.Load()
	if w == 0 || lastTitle.Swap(int64(n)+1) == int64(n)+1 {
		return
	}
	s := title
	if n == 1 {
		s = "1 update - " + title
	} else if n > 1 {
		s = strconv.Itoa(n) + " updates - " + title
	}
	p, _ := windows.UTF16PtrFromString(s)
	setWindowText.Call(w, uintptr(unsafe.Pointer(p)))
}

func focusWindow() {
	if w := mainWindow.Load(); w != 0 {
		if r, _, _ := isIconic.Call(w); r != 0 {
			showWindow.Call(w, windows.SW_RESTORE)
		}
		setForeground.Call(w)
	}
}

func allowFocus() { allowForeground.Call(^uintptr(0)) }

func waitFor(pid int) {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	windows.WaitForSingleObject(h, 20000)
}

func quit() {
	if w := mainWindow.Load(); w != 0 {
		postMessage.Call(w, 0x0010, 0, 0) // WM_CLOSE
		time.Sleep(2 * time.Second)
	}
	os.Exit(0)
}

func complain(s string) {
	t, _ := windows.UTF16PtrFromString(title)
	m, _ := windows.UTF16PtrFromString(s)
	windows.MessageBox(0, m, t, windows.MB_ICONERROR)
}

func window(address, data string) {
	runtime.LockOSThread()
	setDPI.Call(^uintptr(3)) // per-monitor, version 2
	scale := 1.0
	if d, _, _ := getDPI.Call(); d > 0 {
		scale = float64(d) / 96
	}
	w := webview.NewWithOptions(webview.WebViewOptions{
		DataPath: data, AutoFocus: true,
		WindowOptions: webview.WindowOptions{Title: title, Width: uint(1220 * scale), Height: uint(780 * scale), IconId: 1, Center: true},
	})
	if w == nil {
		browserWindow(address, data)
		return
	}
	defer w.Destroy()
	mainWindow.Store(uintptr(w.Window()))
	// A title bar in the app's own colour. Older Windows versions ignore this.
	dark, bar := uint32(1), uint32(0x120f0d) // 0x00BBGGRR
	setAttribute.Call(uintptr(w.Window()), 20, uintptr(unsafe.Pointer(&dark)), 4)
	setAttribute.Call(uintptr(w.Window()), 35, uintptr(unsafe.Pointer(&bar)), 4)
	w.SetSize(int(680*scale), int(480*scale), webview.HintMin)
	w.Navigate(address)
	w.Run()
}

// browserWindow is for a PC without the WebView2 part of Windows: an Edge window with no tabs.
func browserWindow(address, data string) {
	for _, root := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		edge := filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(edge); err == nil {
			if exec.Command(edge, "--app="+address, "--user-data-dir="+data+"-edge", "--no-first-run", "--window-size=1220,780").Run() == nil {
				return
			}
		}
	}
	complain("This needs Microsoft Edge WebView2, which is missing on this PC. Install it from microsoft.com and start again.")
}
