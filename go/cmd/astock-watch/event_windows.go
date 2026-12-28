package main

import "golang.org/x/sys/windows/svc/eventlog"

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
