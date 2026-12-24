package toolcore

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/diag/log"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
)

// The ripgrep backend: process invocation, its JSON stream decoding and the typed errors that wrap a malformed or oversized stream. Split out of grep.go when the 1000-line file limit landed.

func searchWithRipgrep(ctx context.Context, pattern, path, include string, limit int) ([]grepMatch, bool, error) {
	cmd := GetRgSearchCmd(ctx, pattern, path, include, 0)
	if cmd == nil {
		return nil, false, fmt.Errorf("ripgrep not found in $PATH")
	}
	AppendRgIgnoreFiles(cmd, path)
	return searchWithRipgrepCommand(cmd, limit, maxRipgrepJSONLineBytes)
}

// ErrRipgrepJSONOutput identifies output that could not be consumed as a
// complete JSON stream. Callers must not silently switch search engines after
// this error: doing so can miss data beyond the parser's line limit.
var ErrRipgrepJSONOutput = errors.New("ripgrep JSON output error")

// ErrRipgrepJSONOutputTooLong identifies a JSON line larger than the parser's
// configured limit.
var ErrRipgrepJSONOutputTooLong = errors.New("ripgrep JSON output line too long")

// RipgrepJSONError preserves the scanner error after rg has been reaped.
type RipgrepJSONError struct {
	err     error
	tooLong bool
}

func (e *RipgrepJSONError) Error() string {
	if e.tooLong {
		return fmt.Sprintf("ripgrep JSON output line exceeds parser limit: %v", e.err)
	}
	return fmt.Sprintf("ripgrep JSON output could not be scanned: %v", e.err)
}

func (e *RipgrepJSONError) Unwrap() error { return e.err }

func (e *RipgrepJSONError) Is(target error) bool {
	if target == ErrRipgrepJSONOutput {
		return true
	}
	return e.tooLong && target == ErrRipgrepJSONOutputTooLong
}

func NewRipgrepJSONError(err error) *RipgrepJSONError {
	return &RipgrepJSONError{
		err:     err,
		tooLong: errors.Is(err, bufio.ErrTooLong),
	}
}

// RegexWithRipgrepCommand runs the streaming ripgrep parser with an explicit command, primarily for tests.
func RegexWithRipgrepCommand(cmd *exec.Cmd, limit, scannerMaxBytes int, statFns ...func(string) (os.FileInfo, error)) ([]GrepMatch, bool, error) {
	matches, truncated, err := searchWithRipgrepCommand(cmd, limit, scannerMaxBytes, statFns...)
	return exportGrepMatches(matches), truncated, err
}

func searchWithRipgrepCommand(cmd *exec.Cmd, limit, scannerMaxBytes int, statFns ...func(string) (os.FileInfo, error)) ([]grepMatch, bool, error) {
	// Stream rg's stdout line-by-line instead of buffering the entire output.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}

	stat := os.Stat
	if len(statFns) > 0 && statFns[0] != nil {
		stat = statFns[0]
	}
	capacity := max(0, limit)
	statCapacity := ripgrepStatCacheCapacity
	if capacity == 0 {
		statCapacity = 0
	}
	statCache := newBoundedStatCache(statCapacity)
	h := &boundedMatchHeap{}
	var seq int64

	scanner := bufio.NewScanner(stdout)
	// Allow long lines (minified JS etc.) — up to 4 MiB per JSON line.
	initialBufferBytes := min(64*1024, scannerMaxBytes)
	scanner.Buffer(make([]byte, 0, initialBufferBytes), scannerMaxBytes)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var match RipgrepMatch
		if err := json.Unmarshal(line, &match); err != nil {
			continue
		}
		if match.Type != "match" || len(match.Data.Submatches) == 0 {
			continue
		}
		// Only take the first submatch per line (matches original behaviour).
		sub := match.Data.Submatches[0]

		fi, statErr := statCache.get(match.Data.Path.Text, stat)
		if statErr != nil {
			continue // Skip files we can't access.
		}

		seq++
		gm := grepMatch{
			path:     match.Data.Path.Text,
			modTime:  fi.ModTime(),
			lineNum:  match.Data.LineNumber,
			charNum:  sub.Start + 1, // ensure 1-based
			lineText: strings.TrimSpace(match.Data.Lines.Text),
			seq:      seq,
		}

		if capacity > 0 && h.Len() < capacity {
			heap.Push(h, gm)
		} else if capacity > 0 && !evictFirst(gm, (*h)[0]) {
			// gm is less evictable than the root — it deserves a spot.
			(*h)[0] = gm
			heap.Fix(h, 0)
		}
	}

	// If the scan loop stopped early due to a scanner error (most notably
	// bufio.ErrTooLong: a single JSON line — e.g. one match inside a
	// pathologically long line, a minified bundle, a base64 blob — exceeding
	// the 4 MiB buffer above) rather than reaching the pipe's natural EOF,
	// rg may still be mid-write with more output queued. Per os/exec's
	// documented contract, Wait must not be called until all reads from the
	// pipe have completed; skipping this drain lets rg block forever on a
	// full OS pipe buffer once nobody is reading it, and Wait then hangs
	// forever waiting for a process that will never exit on its own.
	// Confirmed by reproduction: a single ~6 MiB matched line reliably hung
	// Wait() indefinitely without this drain.
	scanErr := scanner.Err()
	if scanErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}

	// Wait for rg to finish and check exit code (1 = no matches, not an error).
	if waitErr := cmd.Wait(); waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			// rg exit code 1 = no matches found.
		} else {
			return nil, false, waitErr
		}
	}
	if scanErr != nil {
		return nil, false, NewRipgrepJSONError(scanErr)
	}

	// Extract and sort the bounded heap: newest modTime first, ties by seq asc
	// (preserves original line order within the same file/modTime).
	matches := []grepMatch(*h)
	sort.SliceStable(matches, func(i, j int) bool {
		if !matches[i].modTime.Equal(matches[j].modTime) {
			return matches[i].modTime.After(matches[j].modTime)
		}
		return matches[i].seq < matches[j].seq
	})

	return matches, (limit <= 0 && seq > 0) || (limit > 0 && seq > int64(limit)), nil
}

type RipgrepMatch struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		Lines struct {
			Text string `json:"text"`
		} `json:"lines"`
		LineNumber int `json:"line_number"`
		Submatches []struct {
			Start int `json:"start"`
		} `json:"submatches"`
	} `json:"data"`
}

var GetRg = sync.OnceValue(func() string {
	if testing.Testing() {
		return ""
	}
	path, err := exec.LookPath("rg")
	if err != nil {
		if log.Initialized() {
			slog.Warn("Ripgrep (rg) not found in $PATH. Some grep features might be limited or slower.")
		}
		return ""
	}
	return path
})

func GetRgCmd(ctx context.Context, globPattern string) *exec.Cmd {
	name := GetRg()
	if name == "" {
		return nil
	}
	args := []string{"--files", "--null"}
	if globPattern != "" {
		if !filepath.IsAbs(globPattern) && !strings.HasPrefix(globPattern, "/") {
			globPattern = "/" + globPattern
		}
		args = append(args, "--glob", globPattern)
	}
	cmd := platform.Command(ctx, name, args...)
	return cmd
}

func GetRgSearchCmd(ctx context.Context, pattern, path, include string, contextLines int) *exec.Cmd {
	name := GetRg()
	if name == "" {
		return nil
	}
	return BuildRgSearchCmd(ctx, name, pattern, path, include, contextLines)
}

// buildRgSearchCmd assembles one rg content-search invocation. The
// command is built from an explicitly passed binary path so the
// context-aware fs_grep search can run the identical argument shape in
// tests (getRg returns "" under testing.Testing, see rg.go above).
// contextLines > 0 adds -C N: rg --json then emits "type":"context"
// messages alongside "match" messages.
func BuildRgSearchCmd(ctx context.Context, rgPath, pattern, path, include string, contextLines int) *exec.Cmd {
	// Use -n to show line numbers, -0 for null separation to handle Windows paths
	args := []string{"--json", "-H", "-n", "-0", "-e", pattern}
	if contextLines > 0 {
		args = append(args, "-C", strconv.Itoa(contextLines))
	}
	if include != "" {
		args = append(args, "--glob", include)
	}
	args = append(args, "--", path)

	return platform.Command(ctx, rgPath, args...)
}

// appendRgIgnoreFiles adds the working directory's .gitignore/.rushignore
// files to an rg invocation when they exist. Shared by every rg
// content-search caller so ignore handling cannot drift between them.
func AppendRgIgnoreFiles(cmd *exec.Cmd, rootPath string) {
	// Only add ignore files if they exist.
	var ignoreArgs []string
	for _, ignoreFile := range []string{".gitignore", ".rushignore"} {
		ignorePath := filepath.Join(rootPath, ignoreFile)
		if _, err := os.Stat(ignorePath); err == nil {
			ignoreArgs = append(ignoreArgs, "--ignore-file", ignorePath)
		}
	}
	separator := len(cmd.Args) - 2
	if separator < 1 || cmd.Args[separator] != "--" {
		separator = len(cmd.Args)
	}
	cmd.Args = append(cmd.Args[:separator], append(ignoreArgs, cmd.Args[separator:]...)...)
}

var safeNoArgCommands = map[string]struct{}{
	"cal": {}, "date": {}, "df": {}, "du": {}, "free": {}, "groups": {},
	"hostname": {}, "id": {}, "ps": {}, "pwd": {}, "top": {},
	"type": {}, "uname": {}, "uptime": {}, "whatis": {}, "whereis": {},
	"which": {}, "whoami": {},
}

// isSafeReadOnlyCommand accepts one parsed command with literal argv. Every
// command and option is explicitly classified; unknown forms require a
// permission request.
func IsSafeReadOnlyCommand(command string) bool {
	args, ok := shell.ParseVerbatimCommand(command)
	if !ok {
		return false
	}
	if commandNameMatches(args[0], "git") {
		return isSafeGitCommand(args[1:])
	}
	if commandNameMatches(args[0], "echo") {
		return true
	}
	if commandNameMatches(args[0], "ls") {
		return safeLSArgs(args[1:])
	}
	if len(args) != 1 {
		return false
	}
	for safe := range safeNoArgCommands {
		if commandNameMatches(args[0], safe) {
			return true
		}
	}
	return false
}

func commandNameMatches(actual, expected string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(actual, expected)
	}
	return actual == expected
}

func safeLSArgs(args []string) bool {
	const shortOptions = "aAbBcCdDfFghHiLlmNnopqQrRrsStuUvxX1"
	for _, arg := range args {
		if arg == "--" {
			return true
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		if strings.HasPrefix(arg, "--") {
			if arg == "--all" || arg == "--almost-all" || arg == "--author" ||
				arg == "--color" || arg == "--classify" || arg == "--directory" ||
				arg == "--dereference" || arg == "--human-readable" || arg == "--inode" ||
				arg == "--reverse" || arg == "--recursive" || arg == "--size" ||
				arg == "--sort" || arg == "--time" {
				continue
			}
			if strings.HasPrefix(arg, "--color=") {
				value := strings.TrimPrefix(arg, "--color=")
				if value == "always" || value == "auto" || value == "never" {
					continue
				}
			}
			return false
		}
		for _, option := range arg[1:] {
			if !strings.ContainsRune(shortOptions, option) {
				return false
			}
		}
	}
	return true
}

func isSafeGitCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}

	switch strings.ToLower(args[0]) {
	case "blame", "describe", "grep", "ls-files", "rev-parse", "shortlog", "show", "diff", "log", "status":
		return safeGitReadArgs(args[1:])
	case "branch":
		return safeGitBranchArgs(args[1:])
	case "config":
		return safeGitConfigArgs(args[1:])
	case "remote":
		return safeGitRemoteArgs(args[1:])
	case "tag":
		return safeGitTagArgs(args[1:])
	default:
		return false
	}
}

// safeGitReadArgs intentionally admits no options. A Git read command's
// options can invoke pagers/helpers or write output; callers can authorize
// those forms explicitly when needed.
func safeGitReadArgs(args []string) bool {
	for _, arg := range args {
		if arg != "--" && strings.HasPrefix(arg, "-") {
			return false
		}
	}
	return true
}

func safeGitBranchArgs(args []string) bool {
	list := false
	for i := 0; i < len(args); i++ {
		arg := strings.ToLower(args[i])
		switch {
		case arg == "--":
			return list
		case arg == "--list" || arg == "-l" || strings.HasPrefix(arg, "--list="):
			list = true
		case arg == "--show-current":
		case arg == "--all", arg == "--remotes", arg == "-a", arg == "-r":
			list = true
		case arg == "--contains", arg == "--no-contains", arg == "--merged", arg == "--no-merged", arg == "--points-at", arg == "--sort", arg == "--format":
			if i+1 >= len(args) {
				return false
			}
			i++
			list = true
		case strings.HasPrefix(arg, "--contains="), strings.HasPrefix(arg, "--no-contains="), strings.HasPrefix(arg, "--merged="), strings.HasPrefix(arg, "--no-merged="), strings.HasPrefix(arg, "--points-at="), strings.HasPrefix(arg, "--sort="), strings.HasPrefix(arg, "--format="):
			list = true
		case arg == "--column", arg == "--no-column", arg == "--color", arg == "--no-color" || strings.HasPrefix(arg, "--column=") || strings.HasPrefix(arg, "--color="):
			list = true
		case strings.HasPrefix(arg, "-"):
			return false
		case !list:
			return false
		}
	}
	return true
}

func safeGitConfigArgs(args []string) bool {
	read, scoped := false, false
	for _, arg := range args {
		lower := strings.ToLower(arg)
		switch {
		case lower == "--get", lower == "--get-all", lower == "--get-regexp", lower == "--get-urlmatch", lower == "--list", lower == "-l":
			read = true
		case lower == "--local", lower == "--worktree":
			scoped = true
		// --global, --system and --file= read outside the project.
		case lower == "--null", lower == "-z", lower == "--name-only", lower == "--show-origin", lower == "--show-scope", lower == "--fixed-value":
		case strings.HasPrefix(lower, "--type="), strings.HasPrefix(lower, "--blob="):
		case strings.HasPrefix(lower, "-"):
			return false
		case !read:
			return false
		}
	}
	// Without a scope git also reads the global config, tokens included.
	return read && scoped
}

func safeGitRemoteArgs(args []string) bool {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "-v" || args[0] == "--verbose")) {
		return true
	}
	if args[0] == "show" {
		if len(args) < 2 || args[1] != "-n" {
			return false
		}
		for _, arg := range args[2:] {
			if strings.HasPrefix(arg, "-") {
				return false
			}
		}
		return true
	}

	mode := ""
	for i := 0; i < len(args); i++ {
		arg := strings.ToLower(args[i])
		switch {
		case mode == "" && (arg == "get-url" || arg == "get-branches"):
			mode = arg
		case mode == "get-url" && (arg == "--all" || arg == "--push"):
		case mode == "get-url" && (arg == "--protocol=ssh" || arg == "--protocol=http" || arg == "--protocol=https"):
		case mode != "" && !strings.HasPrefix(arg, "-"):
		case strings.HasPrefix(arg, "-"):
			return false
		default:
			return false
		}
	}
	return mode != ""
}

func safeGitTagArgs(args []string) bool {
	list := false
	for i := 0; i < len(args); i++ {
		arg := strings.ToLower(args[i])
		switch {
		case arg == "--":
			return list
		case arg == "-l" || arg == "--list" || strings.HasPrefix(arg, "--list="):
			list = true
		case arg == "--contains", arg == "--no-contains", arg == "--merged", arg == "--no-merged", arg == "--points-at", arg == "--sort", arg == "--format":
			if i+1 >= len(args) {
				return false
			}
			i++
			list = true
		case strings.HasPrefix(arg, "--contains="), strings.HasPrefix(arg, "--no-contains="), strings.HasPrefix(arg, "--merged="), strings.HasPrefix(arg, "--no-merged="), strings.HasPrefix(arg, "--points-at="), strings.HasPrefix(arg, "--sort="), strings.HasPrefix(arg, "--format="):
			list = true
		case isGitTagNumberFlag(arg):
			list = true
		case strings.HasPrefix(arg, "-"):
			return false
		case !list:
			return false
		}
	}
	return true
}

func isGitTagNumberFlag(arg string) bool {
	if arg == "-n" {
		return true
	}
	if !strings.HasPrefix(arg, "-n") || len(arg) == 2 {
		return false
	}
	for _, r := range arg[2:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func init() {
	if runtime.GOOS == "windows" {
		for _, command := range []string{"ipconfig", "nslookup", "ping", "systeminfo", "tasklist", "where"} {
			safeNoArgCommands[command] = struct{}{}
		}
	}
}

// ssrf_guard.go is an SSRF defense-in-depth gate shared by the download
// and fetch tools. It refuses any HTTP(S) request whose resolved
// destination falls into loopback / RFC1918-private / link-local /
// unique-local / unspecified ranges — the ranges that host cloud
// instance-metadata services (AWS 169.254.169.254, IPv6 fd00:ec2::254),
// internal admin panels, and anything else a prompt-injected or
// malicious model could otherwise exfiltrate through final_text.
//
// The single permission layer is the only other gate, and in non-
// interactive `rush run` / web contexts it auto-approves, so this guard
// is the thing that actually stops a `http://169.254.169.254/latest/
// meta-data/` request from ever leaving the process.
//
// DNS rebinding / TOCTOU: the guard runs at net.Dialer.Control, which
// fires AFTER DNS resolution but BEFORE the TCP connect syscall, and it
// receives the exact resolved IP the kernel is about to dial. That
// closes both the trivial bypass (a hostname resolving straight to
// 169.254.169.254) and the rebinding class (a hostname returning a
// public IP during a pre-check but a private IP at connect time):
// because Control inspects the dial address rather than re-resolving,
// there is no second lookup that can diverge from the first.

// reservedSpecialPurposeCIDRs contains IPv4/IPv6 ranges from IANA Special-Purpose
// Address Registries that are not covered by net.IP's stdlib methods but must
// still be blocked by the SSRF guard. Built at package init time via net.ParseCIDR.
var reservedSpecialPurposeCIDRs []net.IPNet

func init() {
	// IPv4 Special-Purpose Address Registry ranges not covered by stdlib:
	ciders := []string{
		"100.64.0.0/10",      // Shared Address Space (CGNAT), RFC 6598
		"198.18.0.0/15",      // Network Interconnect Device Benchmark Testing, RFC 2544
		"192.0.0.0/24",       // IETF Protocol Assignments, RFC 6890
		"192.0.2.0/24",       // TEST-NET-1, Documentation, RFC 5737
		"198.51.100.0/24",    // TEST-NET-2, Documentation, RFC 5737
		"203.0.113.0/24",     // TEST-NET-3, Documentation, RFC 5737
		"240.0.0.0/4",        // Reserved (formerly Class E), RFC 1112
		"255.255.255.255/32", // Limited broadcast, not a valid HTTP target

		// IPv6 Special-Purpose Address Registry ranges not covered by stdlib:
		"100::/64",       // Discard-Only Address Block, RFC 6666
		"2001:db8::/32",  // Documentation, RFC 3849
		"3fff::/20",      // Documentation, RFC 9637
		"2001:20::/28",   // ORCHIDv2, RFC 7343
		"64:ff9b:1::/48", // Local-use NAT64, RFC 8215
	}

	reservedSpecialPurposeCIDRs = make([]net.IPNet, 0, len(ciders))
	for _, cidr := range ciders {
		_, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(fmt.Sprintf("failed to parse reserved CIDR %q: %v", cidr, err))
		}
		reservedSpecialPurposeCIDRs = append(reservedSpecialPurposeCIDRs, *ipNet)
	}
}

// isReservedSpecialPurposeAddress checks whether ip falls into any IANA
// special-purpose range not already covered by net.IP's stdlib methods.
func isReservedSpecialPurposeAddress(ip net.IP) bool {
	for _, cidr := range reservedSpecialPurposeCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// embeddedIPv4 returns the IPv4 addresses an IPv6 transition address leads to:
// NAT64 (64:ff9b::/96), 6to4 (2002::/16) and Teredo (2001::/32, server and
// obfuscated client).
func embeddedIPv4(ip net.IP) []net.IP {
	if ip.To4() != nil || len(ip) != net.IPv6len {
		return nil
	}
	switch {
	case bytes.HasPrefix(ip, []byte{0, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0}):
		return []net.IP{net.IP(ip[12:16])}
	case ip[0] == 0x20 && ip[1] == 0x02:
		return []net.IP{net.IP(ip[2:6])}
	case bytes.HasPrefix(ip, []byte{0x20, 0x01, 0, 0}):
		return []net.IP{net.IP(ip[4:8]), net.IPv4(^ip[12], ^ip[13], ^ip[14], ^ip[15])}
	}
	return nil
}

// errSSRFBlocked is the sentinel a forbidden dial resolves to. It is
// wrapped into the tool's error path; tests assert on it via
// errors.Is instead of string-matching.
var errSSRFBlocked = errors.New("blocked by SSRF guard: destination resolves to a loopback/private/link-local/metadata range")

// ErrSSRFBlocked is the sentinel returned when the SSRF guard rejects a dial.
var ErrSSRFBlocked = errSSRFBlocked

// IsForbiddenSSRFAddress reports whether ip is in a range the guard rejects.
// A nil IP is treated as forbidden.
func IsForbiddenSSRFAddress(ip net.IP) bool {
	return isForbiddenSSRFAddress(ip)
}

// isForbiddenSSRFAddress reports whether ip is in a range the guard
// rejects. The checks deliberately overlap with the well-known cloud
// metadata endpoints:
//
//   - IsLoopback: 127.0.0.0/8 and ::1.
//   - IsPrivate: 10/8, 172.16/12, 192.168/16 (RFC1918) and IPv6
//     unique-local fc00::/7. fc00::/7 also covers the AWS IMDS IPv6
//     endpoint fd00:ec2::254.
//   - IsLinkLocalUnicast: 169.254.0.0/16 and fe80::/10. 169.254.0.0/16
//     covers the IPv4 metadata endpoint 169.254.169.254 used by AWS,
//     GCP, Azure, Alibaba, Oracle and others.
//   - IsLinkLocalMulticast and IsUnspecified (0.0.0.0, ::): not real
//     HTTP targets, rejected for completeness.
//   - IANA Special-Purpose Address Registry ranges not covered by stdlib:
//   - IPv4: 100.64.0.0/10 (CGNAT, RFC 6598), 198.18.0.0/15 (Benchmark, RFC 2544),
//     192.0.0.0/24 (Protocol Assignments, RFC 6890), 192.0.2.0/24 (TEST-NET-1, RFC 5737),
//     198.51.100.0/24 (TEST-NET-2, RFC 5737), 203.0.113.0/24 (TEST-NET-3, RFC 5737),
//     240.0.0.0/4 (Reserved, RFC 1112), 255.255.255.255/32 (Limited broadcast).
//   - IPv6 transition addresses (see embeddedIPv4) whose IPv4 is forbidden.
//   - IPv6: 100::/64 (Discard-Only, RFC 6666), 2001:db8::/32 (Documentation, RFC 3849),
//     3fff::/20 (Documentation, RFC 9637), 2001:20::/28 (ORCHIDv2, RFC 7343).
//
// A nil ip is treated as forbidden: the caller is expected to have
// parsed one already, and an unparseable dial address is itself the
// danger signal the guard exists to refuse.
func isForbiddenSSRFAddress(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() ||
		isReservedSpecialPurposeAddress(ip) ||
		slices.ContainsFunc(embeddedIPv4(ip), isForbiddenSSRFAddress)
}

// ssrfControlHook is the net.Dialer.Control callback. For "tcp"/"udp"
// the address handed to Control is "<resolved-ip>:<port>"; we parse out
// the IP and reject forbidden ranges. Returning an error here aborts
// the dial before any bytes hit the wire, and the error surfaces through
// http.Client.Do into the tool.
func ssrfControlHook(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: unparseable dial address %q", errSSRFBlocked, address)
	}
	ip := net.ParseIP(host)
	if isForbiddenSSRFAddress(ip) {
		if ip == nil {
			return fmt.Errorf("%w: non-IP dial address %q", errSSRFBlocked, address)
		}
		return fmt.Errorf("%w: %s", errSSRFBlocked, ip)
	}
	return nil
}

// applySSRFGuard installs the dial-time SSRF check on transport unless
// allowPrivate is true. When allowPrivate is true the transport dials
// with a plain dialer (no Control hook), which is the explicit local-dev
// / self-hosted escape hatch for operators who need to fetch from
// 127.0.0.1 or an internal host. Production wiring passes false.
//
// Proxy bypass (found by an independent @oh review of the guard itself):
// http.DefaultTransport.Clone() inherits Proxy: ProxyFromEnvironment.
// Control only ever sees the address actually dialed — if HTTP_PROXY/
// HTTPS_PROXY is set, that address is the proxy, not the request's real
// target, so a guarded client would tunnel straight past the check to
// whatever host the request line names (including a forbidden one). When
// the guard is active we disable Transport-level proxying entirely
// rather than silently trusting an unvalidated proxy hop; a caller that
// truly needs both an egress proxy AND fetches from private ranges
// should build its own client with allowPrivate=true instead of relying
// on the guarded default.
func applySSRFGuard(transport *http.Transport, allowPrivate bool) {
	if allowPrivate {
		transport.DialContext = (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
		return
	}
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   ssrfControlHook,
	}).DialContext
}

// NewSSRFGuardedClient builds the *http.Client used by the download and
// fetch tools when no explicit client is injected. The transport clones
// http.DefaultTransport (inheriting proxy / TLS defaults), is tuned with
// the same idle-connection limits the tools already used, and — unless
// allowPrivate is true — blocks dials to forbidden ranges via Control.
//
// allowPrivate exists for legitimate local-dev / self-hosted use; the
// tool constructors take an *http.Client argument precisely so a caller
// that needs loopback can inject one built with allowPrivate=true rather
// than the guarded default.
func NewSSRFGuardedClient(timeout time.Duration, allowPrivate bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 100
	transport.MaxIdleConnsPerHost = 10
	transport.IdleConnTimeout = 90 * time.Second
	applySSRFGuard(transport, allowPrivate)
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
}
