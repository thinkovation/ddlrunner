package main

import "testing"

func TestImageForVersion(t *testing.T) {
	for num, want := range map[int]string{
		160004: "postgres:16-alpine",
		170000: "postgres:17-alpine",
		100023: "postgres:10-alpine",
		90624:  "postgres:9.6-alpine",
	} {
		if got := imageForVersion(num); got != want {
			t.Errorf("imageForVersion(%d) = %q, want %q", num, got, want)
		}
	}
}

func TestCloneName(t *testing.T) {
	for in, want := range map[string]string{
		"production": "ddlrunner-clone-production",
		"Prod EU":    "ddlrunner-clone-prod_eu",
	} {
		if got := cloneName(in); got != want {
			t.Errorf("cloneName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseDockerPort(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:49153\n":         "49153",
		"0.0.0.0:5000\n[::]:5000\n": "5000",
		"":                          "",
	} {
		if got := parseDockerPort(in); got != want {
			t.Errorf("parseDockerPort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLastLine(t *testing.T) {
	out := "Unable to find image 'postgres:x' locally\ndocker: Error response from daemon: manifest unknown\nSee 'docker run --help'.\n"
	if got, want := lastLine([]byte(out), nil), "Error response from daemon: manifest unknown"; got != want {
		t.Errorf("lastLine = %q, want %q", got, want)
	}
}
