package node

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime/debug"
	"sync"
)

var buildOnce sync.Once
var processBuild Result

// RuntimeBuild identifies the actual service process, not a repository's bin/
// directory or an installation marker that may refer to an older deployment.
// Immutable release paths are expected. Hash once to keep context calls cheap.
func RuntimeBuild() Result {
	buildOnce.Do(func() {
		processBuild = Result{"version": Version, "source": "running_process"}
		if info, ok := debug.ReadBuildInfo(); ok {
			processBuild["go_version"] = info.GoVersion
			processBuild["module"] = info.Main.Path
			for _, setting := range info.Settings {
				switch setting.Key {
				case "vcs.revision":
					processBuild["vcs_revision"] = setting.Value
				case "vcs.modified":
					processBuild["vcs_modified"] = setting.Value
				case "vcs.time":
					processBuild["vcs_time"] = setting.Value
				}
			}
		}
		path, err := os.Executable()
		if err != nil {
			processBuild["executable_error"] = err.Error()
			return
		}
		processBuild["executable_path"] = path
		f, err := os.Open(path)
		if err != nil {
			processBuild["executable_error"] = err.Error()
			return
		}
		defer f.Close()
		hash := sha256.New()
		if _, err = io.Copy(hash, f); err != nil {
			processBuild["executable_error"] = err.Error()
			return
		}
		processBuild["executable_sha256"] = hex.EncodeToString(hash.Sum(nil))
	})
	copy := Result{}
	for k, v := range processBuild {
		copy[k] = v
	}
	return copy
}
