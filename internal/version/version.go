// SPDX-License-Identifier: MIT

// Package version holds build metadata, set at link time via -ldflags -X.
package version

// Version is the EV-Zero release version, from git describe.
var Version = "0.0.0-dev"

// BuildTime is the build timestamp (SOURCE_DATE_EPOCH, RFC 3339 UTC).
var BuildTime = "1970-01-01T00:00:00Z"
