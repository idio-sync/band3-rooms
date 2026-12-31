package main

import (
	"io"
	"testing"
)

func TestSettings(t *testing.T) {
	env := map[string]string{"PARTY_KEYS": "a,b", "PARTY_MONTH_MB": "5", "PARTY_PARTIES": "2"}
	o, err := parseArgs([]string{"-parties", "3"}, func(k string) string { return env[k] }, io.Discard)
	if err != nil || o.limits.MonthBytes != 5_000_000 || o.limits.Parties != 3 || o.keys != "a,b" {
		t.Errorf("%+v %v", o, err)
	}
	none := func(string) string { return "" }
	for _, args := range [][]string{{}, {"-keys", "open", "-phones", "0"}, {"-keys", "open", "extra"}} {
		if _, err := parseArgs(args, none, io.Discard); err == nil {
			t.Errorf("%v was fine", args)
		}
	}
}
