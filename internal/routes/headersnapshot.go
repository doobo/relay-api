package routes

import (
	"net/http"

	"relay-api/internal/util"
)

// The snapshot encoder lives in util so the async usage writer can build the
// JSON itself from raw header sources instead of a per-request closure.
func snapshotHTTPHeaders(header http.Header) *string {
	return util.SnapshotHTTPHeaders(header)
}

func snapshotHeaderMap(headers map[string]string) *string {
	return util.SnapshotHeaderMap(headers)
}
