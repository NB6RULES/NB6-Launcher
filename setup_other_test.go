//go:build !windows

package main

func setTestSetup(f func(string) error) { testSetup = f }
