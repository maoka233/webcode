//go:build darwin

package deploy

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

func plistPath(label string) string {
	return filepath.Join(os.Getenv("HOME"), "Library", "LaunchAgents", label+".plist")
}

func renderPlist(u unitSpec) ([]byte, error) {
	if e := assertSafeLabel(u.Label); e != nil {
		return nil, e
	}
	esc := func(s string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	var args strings.Builder
	for _, a := range u.Arguments {
		args.WriteString("      <string>" + esc(a) + "</string>\n")
	}
	body := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>` + esc(u.Label) + `</string>
  <key>ProgramArguments</key>
  <array>
    <string>` + esc(u.Program) + `</string>
` + args.String() + `  </array>
  <key>WorkingDirectory</key>
  <string>` + esc(u.Directory) + `</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>ProcessType</key>
  <string>Background</string>
  <key>ThrottleInterval</key>
  <integer>10</integer>
  <key>StandardOutPath</key>
  <string>` + esc(u.Stdout) + `</string>
  <key>StandardErrorPath</key>
  <string>` + esc(u.Stderr) + `</string>
</dict>
</plist>
`
	return []byte(body), nil
}

func writeUnit(u unitSpec) error {
	path := plistPath(u.Label)
	body, e := renderPlist(u)
	if e != nil {
		return e
	}
	if st, e := os.Lstat(path); e == nil {
		if !st.Mode().IsRegular() {
			return errors.New("existing LaunchAgent path is not a regular file")
		}
		current, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		if !strings.Contains(string(current), "<string>"+u.Label+"</string>") {
			return errors.New("existing LaunchAgent belongs to another label; refusing to overwrite")
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(path), 0755); e != nil {
		return e
	}
	return atomicFile(path, body, 0600)
}

func launchctl(args ...string) error {
	cmd := exec.Command("launchctl", args...)
	out, e := cmd.CombinedOutput()
	if e != nil {
		return fmt.Errorf("launchctl %s failed: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

func guiDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func loadUnit(label string) error {
	if e := assertSafeLabel(label); e != nil {
		return e
	}
	path := plistPath(label)
	_ = launchctl("bootout", guiDomain()+"/"+label)
	return launchctl("bootstrap", guiDomain(), path)
}

func unloadUnit(label string) error {
	if e := assertSafeLabel(label); e != nil {
		return e
	}
	_ = launchctl("bootout", guiDomain()+"/"+label)
	return nil
}

func hostUnits(s *State, r Runtime) ([]unitSpec, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("this installer currently hosts LaunchAgents on macOS only")
	}
	app, tunnel, issuer := unitNames(s.Profile)
	logs := filepath.Join(s.Profile.Directory, "logs")
	return []unitSpec{
		{Label: app, Program: r.Binary, Arguments: r.Args, Directory: s.Profile.Directory, Stdout: filepath.Join(logs, "app.log"), Stderr: filepath.Join(logs, "app.err.log")},
		{Label: issuer, Program: r.Binary, Arguments: []string{"deploy", "issuer", "--install", s.Profile.Directory}, Directory: s.Profile.Directory, Stdout: filepath.Join(logs, "issuer.log"), Stderr: filepath.Join(logs, "issuer.err.log")},
		{Label: tunnel, Program: r.Cloudflared, Arguments: r.TunnelArgs, Directory: s.Profile.Directory, Stdout: filepath.Join(logs, "tunnel.log"), Stderr: filepath.Join(logs, "tunnel.err.log")},
	}, nil
}
