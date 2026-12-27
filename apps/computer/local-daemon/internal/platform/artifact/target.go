package artifact

import "runtime"

// PlatformTarget converts Go GOOS/GOARCH values into the Node-style target
// key used by distribution.json and manifest.json (for example win32-x64).
func PlatformTarget(goos, goarch string) string {
	platform := goos
	if platform == "windows" {
		platform = "win32"
	}
	arch := goarch
	if arch == "amd64" {
		arch = "x64"
	}
	return platform + "-" + arch
}

// CurrentTarget returns the manifest target key for the running machine.
func CurrentTarget() string {
	return PlatformTarget(runtime.GOOS, runtime.GOARCH)
}
