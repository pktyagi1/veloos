// Package version reports the VeloOS release that built the binaries.
package version

// Version is replaced at release build time with
// -ldflags "-X github.com/pktyagi1/veloos/internal/version.Version=1.0.0".
var Version = "dev"
