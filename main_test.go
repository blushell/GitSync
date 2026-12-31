package main

import (
	"strings"
	"testing"

	"github.com/gitsync/gitsync/internal/changes"
	"github.com/gitsync/gitsync/internal/ui"
)

// Client is nil, so reaching the model would panic: these must stop before that.
func TestAutoAcceptStopsBeforeSending(t *testing.T) {
	secret := []changes.Finding{{Path: "a.go", Rule: "JWT", Preview: "eyJh****"}}
	for want, opt := range map[string]ui.Options{
		"detached":         {},
		"possible secrets": {Branch: "main", Findings: secret},
	} {
		out, err := autoAccept(opt)
		if err == nil || !strings.Contains(err.Error(), want) || out.Accepted {
			t.Errorf("want %q error, got %v (accepted %v)", want, err, out.Accepted)
		}
	}
}
