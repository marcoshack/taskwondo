package main

import (
	"errors"
	"reflect"
	"testing"
)

func TestBrowserCommandKeepsTheURLOneArgument(t *testing.T) {
	const authURL = "https://taskwondo.example.com/oauth/authorize?response_type=code&client_id=taskwondo-mcp" +
		"&redirect_uri=http%3A%2F%2F127.0.0.1%3A5555%2Fcallback&state=abc&code_challenge=xyz&code_challenge_method=S256"
	noWslview := func(string) (string, error) { return "", errors.New("not found") }
	withWslview := func(name string) (string, error) {
		if name == "wslview" {
			return "/usr/bin/wslview", nil
		}
		return "", errors.New("not found")
	}
	cases := []struct {
		name     string
		goos     string
		wsl      bool
		lookPath func(string) (string, error)
		wantName string
		wantArgs []string
	}{
		{"windows", "windows", false, noWslview, "rundll32", []string{"url.dll,FileProtocolHandler", authURL}},
		{"wsl without wslview", "linux", true, noWslview, "rundll32.exe", []string{"url.dll,FileProtocolHandler", authURL}},
		{"wsl with wslview", "linux", true, withWslview, "/usr/bin/wslview", []string{authURL}},
		{"linux", "linux", false, withWslview, "xdg-open", []string{authURL}},
		{"macos", "darwin", false, nil, "open", []string{authURL}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, args, err := browserCommand(tc.goos, tc.wsl, tc.lookPath, authURL)
			if err != nil {
				t.Fatal(err)
			}
			if name != tc.wantName || !reflect.DeepEqual(args, tc.wantArgs) {
				t.Fatalf("argv = %q %q, want %q %q", name, args, tc.wantName, tc.wantArgs)
			}
			for _, a := range append([]string{name}, args...) {
				if a == "cmd" || a == "cmd.exe" || a == "/c" || a == "start" {
					t.Fatalf("argv goes through a shell: %q", args)
				}
			}
		})
	}
}

func TestBrowserCommandRefusesOtherSchemes(t *testing.T) {
	for _, target := range []string{"file:///etc/passwd", "javascript:alert(1)", "calc.exe", "https://", ""} {
		if _, _, err := browserCommand("windows", false, nil, target); err == nil {
			t.Errorf("%q accepted", target)
		}
	}
	if _, _, err := browserCommand("plan9", false, nil, "https://taskwondo.example.com"); err == nil {
		t.Error("unknown platform accepted")
	}
}
