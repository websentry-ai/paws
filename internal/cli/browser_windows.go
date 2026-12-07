//go:build windows

package cli

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows/registry"
)

// browserFor is the user's web browser set to open file, or nil. paws ui opens a local .html file, and Windows asks
// which app should open one (or opens an editor) once Visual Studio Code or Cursor has registered for .html; the
// browser the user picked for http links is the one that should show the page.
func browserFor(file string) *exec.Cmd {
	choice, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\Shell\Associations\UrlAssociations\http\UserChoice`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	progID, _, err := choice.GetStringValue("ProgId")
	choice.Close()
	if err != nil || progID == "" {
		return nil
	}
	open, err := registry.OpenKey(registry.CLASSES_ROOT, progID+`\shell\open\command`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	command, _, err := open.GetStringValue("")
	open.Close()
	if err != nil {
		return nil
	}
	exe, line, ok := browserCommandLine(command, file)
	if !ok {
		return nil
	}
	cmd := exec.Command(exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
	return cmd
}
