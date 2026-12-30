package main

import (
	"io"
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	env := map[string]string{
		"REPORTS_DIR": "/var/lib/band3-reports", "REPORTS_REPO": "a/b", "REPORTS_APP_ID": "1",
		"REPORTS_APP_KEY": "key.pem", "REPORTS_MONTH_MB": "100", "REPORTS_PER_DAY": "3",
	}
	get := func(k string) string { return env[k] }
	o, err := parseArgs([]string{"-per-day", "7"}, get, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if o.listen != "127.0.0.1:19534" || o.limits.PerDay != 7 || o.limits.MonthBytes != 100_000_000 || o.limits.QueueBytes != 500_000_000 {
		t.Errorf("%+v", o)
	}
	env["REPORTS_QUEUE_MB"] = "lots"
	if _, err := parseArgs(nil, get, io.Discard); err == nil || !strings.Contains(err.Error(), "REPORTS_QUEUE_MB") {
		t.Error(err)
	}
	delete(env, "REPORTS_QUEUE_MB")
	delete(env, "REPORTS_APP_KEY")
	if _, err := parseArgs(nil, get, io.Discard); err == nil || !strings.Contains(err.Error(), "REPORTS_APP_KEY") {
		t.Error(err)
	}
}
