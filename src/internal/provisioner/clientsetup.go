package provisioner

import (
	"fmt"
	"strings"
)

// The file the client setup writes the host CA line to, and the dashboard
// refers to.
const clientKnownHostsFile = "~/.ssh/known_hosts_podforge"

// shellQuote returns s as one single-quoted POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sshKnownHostsLine is the one line an OpenSSH client needs to recognise
// every pod: it trusts host keys because the host CA signed them, instead of
// trusting whatever key shows up first.
func (c *Config) sshKnownHostsLine(hostCAPublicKey string) string {
	// Key type and key only; a comment is of no use in known_hosts.
	fields := strings.Fields(hostCAPublicKey)
	if len(fields) > 2 {
		fields = fields[:2]
	}
	return "@cert-authority " + c.sshHostPattern() + " " + strings.Join(fields, " ")
}

func (c *Config) sshHostPattern() string { return "*.ssh." + c.BaseDomain }

// sshClientSetup returns the shell commands that prepare an OpenSSH client
// for the dev pods. The dashboard shows them for copy and paste, so they
// have to work in sh, bash and zsh and be safe to run again:
//
//   - the known_hosts line is (re)written, which also picks up a new host CA;
//   - the Host block is appended to ~/.ssh/config only if it is not there.
//
// SSH reaches a pod through the gateway: TLS (with the pod's name as SNI)
// only gets the connection to the right pod, SSH runs inside it.
func (c *Config) sshClientSetup(hostCAPublicKey string) string {
	pattern := c.sshHostPattern()
	proxy := fmt.Sprintf("openssl s_client -quiet -connect %s:%d -servername %%h 2>/dev/null",
		c.External.Host, c.External.SSHPort)
	return strings.Join([]string{
		"mkdir -p -m 700 ~/.ssh",
		"printf '%s\\n' " + shellQuote(c.sshKnownHostsLine(hostCAPublicKey)) + " > " + clientKnownHostsFile,
		"grep -qsF " + shellQuote("Host "+pattern) + " ~/.ssh/config || cat >> ~/.ssh/config <<'PODFORGE_SSH'",
		"",
		"Host " + pattern,
		"  User " + c.Workspaces.User,
		"  IdentityFile ~/.ssh/id_ed25519",
		"  CertificateFile ~/.ssh/id_ed25519-cert.pub",
		"  IdentitiesOnly yes",
		"  UserKnownHostsFile " + clientKnownHostsFile,
		"  StrictHostKeyChecking yes",
		"  ProxyCommand sh -c '" + proxy + "'",
		"PODFORGE_SSH",
	}, "\n") + "\n"
}
