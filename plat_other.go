//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

// Enough to run the tests and look at the interface away from Windows.

var errOnlyWindows = errors.New("this part only works on Windows")

func hide(*exec.Cmd)                                   {}
func freeSpace(string) int64                           { return -1 }
func memoryGB() int                                    { return 32 }
func graphics() string                                 { return "Test graphics card" }
func userFolders() []string                            { return []string{os.Getenv("NB6_TEST_DOWNLOADS")} }
func start(path, dir string, args ...string) error     { return errOnlyWindows }
func runScript(ctx context.Context, path string) error { return errOnlyWindows }
func powershell(args ...string) *exec.Cmd              { return exec.Command("true") }
func openLink(string) error                            { return nil }
func enableHypervisor() error                          { return errOnlyWindows }
func setSignIn(bool) error                             { return errOnlyWindows }
func signInOn() bool                                   { return false }
func setTitle(int)                                     {}
func focusWindow()                                     {}
func allowFocus()                                      {}
func waitFor(int)                                      {}
func quit()                                            { os.Exit(0) }
func complain(s string)                                { fmt.Println(s) }
func window(address, data string)                      { fmt.Println(address); select {} }
