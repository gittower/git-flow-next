package version

// Version is the current version of git-flow-next.
const Version = "2.1.0"

var (
	// BuildTime is set by the linker for release builds.
	BuildTime string

	// GitCommit is set by the linker for release builds.
	GitCommit string
)

// GetVersionInfo returns a formatted version string
func GetVersionInfo() string {
	if BuildTime != "" && GitCommit != "" {
		return Version + " (built " + BuildTime + " from " + GitCommit + ")"
	}
	return Version
}
