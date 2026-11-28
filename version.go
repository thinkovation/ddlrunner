package main

import "runtime/debug"

// version is set at release build time:
//
//	go build -ldflags "-X main.version=v1.2.3"
//
// Otherwise it falls back to the module version recorded by `go install
// github.com/thinkovation/ddlrunner@vX.Y.Z`, then to "dev".
var version = ""

func appVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}
