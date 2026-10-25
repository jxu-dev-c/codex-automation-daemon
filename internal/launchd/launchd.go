// Package launchd installs cad as a per-user LaunchAgent.
package launchd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/jasonxu/codex-automation-daemon/internal/paths"
)

const Label = "com.jasonxu.cad"

func PlistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

func domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

var plistTmpl = template.Must(template.New("plist").Funcs(template.FuncMap{"x": xmlEscape}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>{{x .Label}}</string>
  <key>ProgramArguments</key>
  <array>
    <string>{{x .Binary}}</string>
    <string>daemon</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key>
  <dict><key>SuccessfulExit</key><false/></dict>
  <key>ProcessType</key><string>Adaptive</string>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>ExitTimeOut</key><integer>30</integer>
  <key>WorkingDirectory</key><string>{{x .Home}}</string>
  <key>StandardOutPath</key><string>{{x .Log}}</string>
  <key>StandardErrorPath</key><string>{{x .Log}}</string>
  <key>EnvironmentVariables</key>
  <dict>
{{- range $k, $v := .Env}}
    <key>{{x $k}}</key><string>{{x $v}}</string>
{{- end}}
  </dict>
</dict>
</plist>
`))

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xmlEscapeTo(&b, s)
	return b.String()
}

func xmlEscapeTo(b *bytes.Buffer, s string) error {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")
	_, err := b.WriteString(r.Replace(s))
	return err
}

// LoginPath captures PATH from the user's login shell so nvm/homebrew tools resolve.
func LoginPath() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	out, err := exec.Command(shell, "-lic", `printf "__CADPATH__%s" "$PATH"`).Output()
	if err == nil {
		if i := strings.LastIndex(string(out), "__CADPATH__"); i >= 0 {
			if p := strings.TrimSpace(string(out[i+len("__CADPATH__"):])); p != "" {
				return p
			}
		}
	}
	return os.Getenv("PATH")
}

// Render returns the plist for the given cad binary.
func Render(binary string, env map[string]string) ([]byte, error) {
	home, _ := os.UserHomeDir()
	var b bytes.Buffer
	err := plistTmpl.Execute(&b, map[string]any{
		"Label": Label, "Binary": binary, "Home": home,
		"Log": filepath.Join(paths.Logs(), "daemon.log"), "Env": env,
	})
	return b.Bytes(), err
}

// Install writes the plist and (re)bootstraps the agent.
func Install(binary string, env map[string]string) error {
	if err := os.MkdirAll(paths.Logs(), 0o755); err != nil {
		return err
	}
	b, err := Render(binary, env)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(PlistPath()), 0o755); err != nil {
		return err
	}
	_ = Uninstall(false)
	if err := os.WriteFile(PlistPath(), b, 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("launchctl", "bootstrap", domain(), PlistPath()).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
	}
	return nil
}

// Uninstall boots the agent out; removePlist also deletes the plist.
func Uninstall(removePlist bool) error {
	_ = exec.Command("launchctl", "bootout", domain()+"/"+Label).Run()
	if removePlist {
		if err := os.Remove(PlistPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Restart kicks the running agent.
func Restart() error {
	out, err := exec.Command("launchctl", "kickstart", "-k", domain()+"/"+Label).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl kickstart: %v: %s", err, out)
	}
	return nil
}

// Print returns `launchctl print` output for the agent.
func Print() (string, error) {
	out, err := exec.Command("launchctl", "print", domain()+"/"+Label).CombinedOutput()
	return string(out), err
}
