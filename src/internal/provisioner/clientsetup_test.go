package provisioner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const testHostCA = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostCAHostCAHostCAHostCAHostCAHostCAHostCAHo podforge host CA (podforge)"

// runSetup runs the client setup the way a user would after pasting it into
// a terminal, with HOME pointing at an empty directory.
func runSetup(t *testing.T, shell, home, script string) {
	t.Helper()
	cmd := exec.Command(shell)
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", shell, err, out)
	}
}

func TestSSHClientSetupScript(t *testing.T) {
	h := newHarness(t)
	script := h.cfg.sshClientSetup(testHostCA)
	wantLine := "@cert-authority *.ssh.podforge.localhost ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostCAHostCAHostCAHostCAHostCAHostCAHostCAHo\n"

	for _, shell := range []string{"sh", "bash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			t.Logf("%s is not installed; not tested with it", shell)
			continue
		}
		t.Run(shell, func(t *testing.T) {
			home := t.TempDir()
			// An existing configuration must survive.
			if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
				t.Fatal(err)
			}
			existing := "Host elsewhere\n  User someone\n"
			config := filepath.Join(home, ".ssh", "config")
			if err := os.WriteFile(config, []byte(existing), 0o600); err != nil {
				t.Fatal(err)
			}

			runSetup(t, shell, home, script)

			known, err := os.ReadFile(filepath.Join(home, ".ssh", "known_hosts_podforge"))
			if err != nil || string(known) != wantLine {
				t.Fatalf("known_hosts_podforge = %q, %v; want %q", known, err, wantLine)
			}
			got, _ := os.ReadFile(config)
			if !strings.HasPrefix(string(got), existing) {
				t.Errorf("the existing configuration was not kept:\n%s", got)
			}
			for _, want := range []string{
				"\nHost *.ssh.podforge.localhost\n",
				"\n  User dev\n",
				"\n  UserKnownHostsFile ~/.ssh/known_hosts_podforge\n",
				"\n  StrictHostKeyChecking yes\n",
				"\n  ProxyCommand sh -c 'openssl s_client -quiet -connect 127.0.0.1:2222 -servername %h 2>/dev/null'\n",
			} {
				if !strings.Contains(string(got), want) {
					t.Errorf("~/.ssh/config lacks %q:\n%s", want, got)
				}
			}

			// Running it again, after the host CA was replaced: the new
			// key is trusted and the Host block is not added twice.
			runSetup(t, shell, home, h.cfg.sshClientSetup("ssh-ed25519 AAAAnewca comment"))
			known, _ = os.ReadFile(filepath.Join(home, ".ssh", "known_hosts_podforge"))
			if string(known) != "@cert-authority *.ssh.podforge.localhost ssh-ed25519 AAAAnewca\n" {
				t.Errorf("known_hosts_podforge after a CA change = %q", known)
			}
			again, _ := os.ReadFile(config)
			if n := strings.Count(string(again), "Host *.ssh.podforge.localhost"); n != 1 {
				t.Errorf("the Host block appears %d times after a second run", n)
			}
		})
	}
}

// The setup must also work on a machine that has no ~/.ssh yet, and OpenSSH
// must accept the configuration it writes.
func TestSSHClientSetupOnAFreshMachine(t *testing.T) {
	h := newHarness(t)
	home := t.TempDir()
	runSetup(t, "sh", home, h.cfg.sshClientSetup(testHostCA))

	if info, err := os.Stat(filepath.Join(home, ".ssh")); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("~/.ssh: %v, mode %v; want 0700", err, info.Mode().Perm())
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not installed; the written configuration is not parsed")
	}
	// ssh takes ~ from the password database, not from $HOME, so point the
	// paths at the test directory before asking ssh what it understood.
	raw, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		t.Fatal(err)
	}
	rewritten := filepath.Join(home, "config-for-test")
	if err := os.WriteFile(rewritten, []byte(strings.ReplaceAll(string(raw), "~/", home+"/")), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ssh", "-F", rewritten, "-G", "demo-0.ssh.podforge.localhost").CombinedOutput()
	if err != nil {
		t.Fatalf("ssh rejects the written configuration: %v\n%s", err, out)
	}
	effective := strings.ToLower(string(out))
	for _, want := range []string{
		"user dev\n",
		"stricthostkeychecking true\n",
		"identitiesonly yes\n",
		"userknownhostsfile " + strings.ToLower(home) + "/.ssh/known_hosts_podforge\n",
		"proxycommand sh -c 'openssl s_client -quiet -connect 127.0.0.1:2222 -servername %h 2>/dev/null'\n",
	} {
		if !strings.Contains(effective, want) {
			t.Errorf("ssh -G lacks %q in:\n%s", want, out)
		}
	}
	// A host outside the pattern must not be affected.
	other, _ := exec.Command("ssh", "-F", rewritten, "-G", "example.org").CombinedOutput()
	if strings.Contains(strings.ToLower(string(other)), "proxycommand") {
		t.Errorf("the Host block applies to unrelated hosts:\n%s", other)
	}
}

func TestShellQuote(t *testing.T) {
	for _, s := range []string{"plain", "", "it's", `$(touch pwned) ` + "`id`" + ` "x" \ ; & | > <`, "two\nlines", "''"} {
		out, err := exec.Command("sh", "-c", "printf %s "+shellQuote(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("shellQuote(%q) came back as %q (%v)", s, out, err)
		}
	}
}

func TestConfigRejectsUnsafeHostAndUser(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"host with a quote":   func(c *Config) { c.External.Host = "127.0.0.1'; rm -rf ~; '" },
		"host with a space":   func(c *Config) { c.External.Host = "a b" },
		"empty host":          func(c *Config) { c.External.Host = "" },
		"user with a newline": func(c *Config) { c.Workspaces.User = "dev\n  ProxyCommand evil" },
		"port out of range":   func(c *Config) { c.External.SSHPort = 70000 },
	} {
		h := newHarness(t)
		cfg := *h.cfg
		change(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: configuration was accepted", name)
		}
	}
	h := newHarness(t)
	if err := h.cfg.Validate(); err != nil {
		t.Fatalf("the test configuration itself is invalid: %v", err)
	}
}
