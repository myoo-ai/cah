package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// baseMach lists the mach services every sandboxed process may look up. The
// keychain services (com.apple.SecurityServer, com.apple.securityd.xpc) are
// left out on purpose, so the agent cannot read the login keychain.
var baseMach = []string{
	"com.apple.system.opendirectoryd.libinfo",
	"com.apple.bsd.dirhelper",
	"com.apple.system.logger",
	"com.apple.logd",
}

// hiddenReads are host subtrees the agent may not read unless Policy re-allows a path below them.
var hiddenReads = []string{
	"/Users",
	"/private/var/folders",
	"/Volumes",
	"/private/tmp",
	"/Library/Application Support/ClaudeCode",
}

var deviceWrites = []string{"/dev/null", "/dev/tty", "/dev/stdout", "/dev/stderr", "/dev/dtracehelper"}

const profileBase = `(version 1)
(deny default (with message "cah"))
(allow process-exec process-fork)
(allow signal process-info* (target same-sandbox))
(allow sysctl-read)
(allow ipc-posix-sem ipc-posix-shm)
(deny system-fcntl (fcntl-command 80 110))
(allow system-socket (socket-domain AF_UNIX))
`

// profileDevices follows the read rules. It keeps directory metadata visible
// for realpath, and lets the agent use ptys it creates. Terminals of other
// sessions stay unreadable so their keystrokes cannot be read.
const profileDevices = `(allow file-read-metadata (vnode-type DIRECTORY))
(allow file-read* (literal "/"))
(allow pseudo-tty)
(deny file-read* (regex #"^/dev/ttys[0-9]+$"))
(allow file-read* file-write* (require-all (regex #"^/dev/ttys[0-9]+$") (extension "com.apple.sandbox.pty")))
(allow file-write* (regex #"^/dev/ttys[0-9]+$"))
(allow file-read* file-write* file-ioctl (literal "/dev/ptmx"))
(allow file-ioctl (literal "/dev/null") (literal "/dev/tty") (regex #"^/dev/ttys[0-9]+$"))
(deny file-ioctl (ioctl-command TIOCSTI))
(allow file-write-data (subpath "/dev/fd"))
`

// Profile returns the Seatbelt (SBPL) profile that enforces p. Paths in p
// must be absolute. Rules later in the profile override earlier ones.
func Profile(p Policy) string {
	var b strings.Builder
	b.WriteString(profileBase)
	writeRule(&b, "allow mach-lookup", "(global-name %s)", append(append([]string{}, baseMach...), p.Mach...))

	hidden := append([]string{}, hiddenReads...)
	if home, err := os.UserHomeDir(); err == nil {
		hidden = append(hidden, resolvedVariants(filepath.Clean(home))...)
	}
	b.WriteString("(allow file-read*)\n")
	// Seatbelt lets a process exec a binary it may not read, so exec follows the read rules.
	writeRule(&b, "deny file-read* process-exec", "(subpath %s)", append(hidden, expand(p.Hide)...))
	writeRule(&b, "allow file-read* process-exec", "(subpath %s)", expand(append(append([]string{p.Root}, p.Read...), p.Write...)))
	b.WriteString(profileDevices)

	writeRule(&b, "allow file-write*", "(subpath %s)", expand(append([]string{p.Root}, p.Write...)))
	writeRule(&b, "allow file-write*", "(literal %s)", deviceWrites)
	writeRule(&b, "deny file-write-unlink", "(literal %s)", []string{p.Root})
	writeRule(&b, "deny process-exec file-read*", "(literal %s)", expand(p.DenyExec))

	writeRule(&b, "allow network-bind", "(local unix-socket (subpath %s))", []string{p.Root})
	writeRule(&b, "allow network-outbound", "(remote unix-socket (subpath %s))", []string{p.Root})
	switch {
	case p.LocalNetwork:
		b.WriteString("(allow network-bind network-inbound (local ip \"localhost:*\"))\n")
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
	case p.ProxyPort > 0:
		fmt.Fprintf(&b, "(allow network-outbound (remote ip \"localhost:%d\"))\n", p.ProxyPort)
	}
	return b.String()
}

// writeRule writes one rule with a filter per value, built from the filter
// format and the quoted value. It writes nothing for an empty list.
func writeRule(b *strings.Builder, action, filter string, values []string) {
	if len(values) == 0 {
		return
	}
	b.WriteString("(" + action)
	for _, v := range values {
		b.WriteString("\n  ")
		fmt.Fprintf(b, filter, sbplString(v))
	}
	b.WriteString(")\n")
}

func expand(paths []string) []string {
	var out []string
	for _, p := range paths {
		out = append(out, resolvedVariants(p)...)
	}
	return out
}

// sbplString quotes s as an SBPL string literal.
func sbplString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}
