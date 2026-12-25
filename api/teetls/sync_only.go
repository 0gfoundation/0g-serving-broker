package teetls

import (
	"errors"
	"fmt"
	"strings"
)

// A replacement CVM cannot serve jobs persisted on its predecessor. Keep
// admission independent of deployment flags until cross-release routing exists.
func validateSyncLine(c *Config) error {
	if c.Line == nil {
		return errors.New("missing TeeTLS Line")
	}
	if c.Line.JobsDirectory != "" || c.Line.MaxJobs != 0 || c.TaskDirectory != "" || c.MaxVideoTasks != 0 {
		return errors.New("TeeTLS is synchronous only: remove JobsDirectory, MaxJobs, TaskDirectory and MaxVideoTasks")
	}
	for name, v := range c.Vendors {
		if v.VideoFormat != "" || v.VideoPollPrefix != "" || len(v.VideoSubmitPaths) != 0 {
			return fmt.Errorf("TeeTLS video is disabled for %s", name)
		}
		for _, paths := range []map[string]string{v.Operations, v.PluginPaths} {
			for op, path := range paths {
				if jobPath(op) || jobPath(path) {
					return fmt.Errorf("TeeTLS asynchronous route disabled for %s: %s", name, op)
				}
			}
		}
		for model, ops := range v.Capabilities {
			for _, op := range ops {
				if jobPath(op) {
					return fmt.Errorf("TeeTLS asynchronous capability disabled for %s: %s", model, op)
				}
			}
		}
	}
	return nil
}

func jobPath(path string) bool {
	path = strings.TrimPrefix(path, "/v1")
	return path == "/videos" || strings.HasPrefix(path, "/videos/") ||
		path == "/async" || strings.HasPrefix(path, "/async/")
}

var errAsyncRequest = errors.New("asynchronous requests are disabled")

// Check every occurrence, even if a second JSON field overrides the first.
type syncFlag struct{ enforce bool }

func (flag *syncFlag) UnmarshalJSON(data []byte) error {
	if flag.enforce && string(data) != "false" {
		return errAsyncRequest
	}
	return nil
}
