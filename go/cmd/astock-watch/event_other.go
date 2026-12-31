//go:build !windows

package main

import "errors"

func cpuTimes() cpuSample { return cpuSample{} }

func event(string, bool) error { return errors.New("Windows Application log required") }
