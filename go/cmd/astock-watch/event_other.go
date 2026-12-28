//go:build !windows

package main

import "errors"

func event(string, bool) error { return errors.New("Windows Application log required") }
