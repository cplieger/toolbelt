package toolbelt

import (
	"fmt"
	"path/filepath"
	"strings"
)

// pathComponent reports whether s can be joined onto a directory as one
// path element: neither the directory itself nor its parent, no separator
// of either convention, no NUL (which no filesystem call accepts), and
// nothing filepath.Base would rewrite.
func pathComponent(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00") && s == filepath.Base(s)
}

// versionDirName is version's directory under its tool's opt dir: every byte
// outside [A-Za-z0-9._+-] percent-encoded, so a tag such as kustomize/v5.8.3
// is one path component and two tags never share a directory.
// invalidRecordedBin names the first recorded bin of st that is not one path
// component by its tools-state.json field and index, such as "pm_bins[1]",
// and is "" when every one is.
func invalidRecordedBin(st *ToolStatus) string {
	for i, b := range st.Bins {
		if !pathComponent(b) {
			return fmt.Sprintf("bins[%d]", i)
		}
	}
	for i, b := range st.PMBins {
		if !pathComponent(b) {
			return fmt.Sprintf("pm_bins[%d]", i)
		}
	}
	return ""
}

func versionDirName(version string) string {
	var b strings.Builder
	for i := range len(version) {
		c := version[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._+-", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
