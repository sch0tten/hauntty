package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
)

// Shell completions are installed when the operator asks for them:
//
//	hauntty completion install [--shell bash|zsh|fish]
//
// They are written only by this command, never as a side effect of another.
// The first run of a binary is often not on the operator's machine: connect
// runs it on every host it deploys to, and a tool that says it installs
// nothing must not leave a file in each of those home directories.

// newCompletionInstallCmd is `hauntty completion install`, its --shell
// bound to shell.
func newCompletionInstallCmd(shell *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Write the completion script for your shell into your home directory",
		Long: `Write hauntty's completion script for your shell (from $SHELL, or --shell)
into the per-user completion directory, and say where it went. This is the
only command that writes it; 'hauntty completion <shell>' prints the script
instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			sh := *shell
			if sh == "" {
				sh = detectShell()
			}
			path, err := installCompletions(cmd.Root(), sh)
			if err != nil {
				return err
			}
			fmt.Printf("completions for %s written to %s\n", sh, path)
			fmt.Printf("restart your shell, or: source %s\n", path)
			return nil
		},
	}
	cmd.Flags().StringVar(shell, "shell", "", "bash, zsh or fish (default: from $SHELL)")
	return cmd
}

var completionInstallCmd = newCompletionInstallCmd(new(string))

// addCompletionInstall hangs `install` under cobra's own `completion` command.
func addCompletionInstall(root *cobra.Command) {
	root.InitDefaultCompletionCmd()
	c, _, err := root.Find([]string{"completion"})
	if err != nil || c == root {
		return
	}
	for _, sub := range c.Commands() {
		if sub == completionInstallCmd {
			return
		}
	}
	c.AddCommand(completionInstallCmd)
}

// installCompletions writes the completion script for shell and returns its path.
func installCompletions(root *cobra.Command, shell string) (string, error) {
	path := completionPath(shell)
	if path == "" {
		return "", fmt.Errorf("no completion script for shell %q: pass --shell bash, zsh or fish", shell)
	}
	var buf bytes.Buffer
	var err error
	switch shell {
	case "bash":
		err = root.GenBashCompletionV2(&buf, true)
	case "zsh":
		err = root.GenZshCompletion(&buf)
	case "fish":
		err = root.GenFishCompletion(&buf, true)
	}
	if err != nil {
		return "", err
	}
	// The directories are the shared per-user locations every shell's own
	// tooling also creates (~/.local/share, ~/.config, …): readable by
	// others, as those tools make them. The script is written the way a
	// package would install it, readable by others: it is generated from
	// the command set and holds nothing of this user's.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func detectShell() string {
	shell := os.Getenv("SHELL")
	switch filepath.Base(shell) {
	case "bash":
		return "bash"
	case "zsh":
		return "zsh"
	case "fish":
		return "fish"
	}
	return ""
}

func completionPath(shell string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	switch shell {
	case "bash":
		// Standard user-local bash completion dir
		return filepath.Join(home, ".local", "share", "bash-completion", "completions", "hauntty")
	case "zsh":
		return filepath.Join(home, ".zsh", "completions", "_hauntty")
	case "fish":
		return filepath.Join(home, ".config", "fish", "completions", "hauntty.fish")
	}
	return ""
}
