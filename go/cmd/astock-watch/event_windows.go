package main

import (
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/eventlog"
	"unsafe"
)

var systemTimes = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemTimes")

func cpuTimes() cpuSample {
	var idle, kernel, user uint64
	ok, _, _ := systemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	if ok == 0 {
		return cpuSample{}
	}
	return cpuSample{idle, kernel + user}
}

func event(msg string, failed bool) error {
	log, err := eventlog.Open("YuqingAStockWatch")
	if err != nil {
		return err
	}
	defer log.Close()
	if failed {
		return log.Error(921, msg)
	}
	return log.Info(920, msg)
}
