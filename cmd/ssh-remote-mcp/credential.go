package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/term"

	"ssh-remote-mcp/internal/config"
	"ssh-remote-mcp/internal/ssh"
)

const credentialUsage = `Manage local SSH credentials stored in <data_dir>/credentials (mode 0600).
Adding a credential verifies SSH connectivity with strict host key checking
before the credential is written.

Usage:
  ssh-remote-mcp credential set [flags] <id>
  ssh-remote-mcp credential import [flags] <id> <file>
  ssh-remote-mcp credential remove [flags] <id>
  ssh-remote-mcp credential list [flags]

Flags for set/import:
  --host <host>                    target SSH host for connectivity verification (required)
  --port <port>                    target SSH port (default 22)
  --username <user>                target SSH username (required)
  --host-key-fingerprint <SHA256>  pinned SHA256 host key fingerprint
  --known-hosts <path>             known_hosts path override
  --config <path>                  config.yaml path
  --data-dir <dir>                 data directory override
  --stdin                          set only: read the password from standard input

Examples:
  ssh-remote-mcp credential set lab1 --host 192.0.2.10 --username ops
  printf '%s\n' "$SSH_PASSWORD" | ssh-remote-mcp credential set --stdin --host 192.0.2.10 --username ops lab1
  ssh-remote-mcp credential import --host 192.0.2.10 --username ops lab1 /secure/password.txt
  ssh-remote-mcp credential list
  ssh-remote-mcp credential remove lab1

After saving credential <id>, add the host with auth_type "password" and
auth_ref "credential:<id>".
`

type credentialFlags struct {
	configPath  string
	dataDir     string
	knownHosts  string
	host        string
	username    string
	fingerprint string
	port        int
}

func (c *credentialFlags) register(fs *flag.FlagSet, withTarget bool) {
	fs.StringVar(&c.configPath, "config", "", "path to config.yaml")
	fs.StringVar(&c.dataDir, "data-dir", "", "override data directory")
	if withTarget {
		fs.StringVar(&c.knownHosts, "known-hosts", "", "known_hosts path override")
		fs.StringVar(&c.host, "host", "", "target SSH host for connectivity verification")
		fs.IntVar(&c.port, "port", 22, "target SSH port")
		fs.StringVar(&c.username, "username", "", "target SSH username")
		fs.StringVar(&c.fingerprint, "host-key-fingerprint", "", "pinned SHA256 host key fingerprint")
	}
}

func runCredentialCommand(args []string) int {
	return runCredential(args, os.Stdin, os.Stdout, os.Stderr, term.IsTerminal(int(os.Stdin.Fd())))
}

func runCredential(args []string, stdin io.Reader, stdout, stderr io.Writer, tty bool) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, credentialUsage)
		return 2
	}
	switch args[0] {
	case "-h", "--help", "help":
		_, _ = io.WriteString(stdout, credentialUsage)
		return 0
	case "set":
		return runCredentialSet(args[1:], stdin, stdout, stderr, tty)
	case "import":
		return runCredentialImport(args[1:], stdout, stderr)
	case "remove":
		return runCredentialRemove(args[1:], stdout, stderr)
	case "list":
		return runCredentialList(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "credential: unknown subcommand %q\n\n%s", args[0], credentialUsage)
		return 2
	}
}

// splitFlexibleArgs allows flags to appear before or after positional
// arguments. Value flags consume the following argument unless written as
// --flag=value. Boolean flags are listed in boolFlags.
func splitFlexibleArgs(args []string, boolFlags map[string]bool) (flagArgs, positional []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			name := strings.TrimLeft(a, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				flagArgs = append(flagArgs, a)
				continue
			}
			if name == "h" || name == "help" || boolFlags[name] {
				flagArgs = append(flagArgs, a)
				continue
			}
			flagArgs = append(flagArgs, a)
			if i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		positional = append(positional, a)
	}
	return flagArgs, positional
}

func loadCredentialConfig(configPath, dataDir, knownHosts string) (*config.Config, *config.Paths, error) {
	type savedEnv struct {
		key string
		val string
		had bool
	}
	var saved []savedEnv
	setEnv := func(key, val string) {
		old, had := os.LookupEnv(key)
		saved = append(saved, savedEnv{key, old, had})
		_ = os.Setenv(key, val)
	}
	if dataDir != "" {
		setEnv(config.EnvDataDir, dataDir)
	}
	if knownHosts != "" {
		setEnv(config.EnvKnownHosts, knownHosts)
	}
	defer func() {
		for i := len(saved) - 1; i >= 0; i-- {
			if saved[i].had {
				_ = os.Setenv(saved[i].key, saved[i].val)
			} else {
				_ = os.Unsetenv(saved[i].key)
			}
		}
	}()
	return config.Load(configPath)
}

// parseCredentialFlags parses flags in any position. exitCode is -1 when
// parsing succeeded and execution should continue.
func parseCredentialFlags(fs *flag.FlagSet, args []string, boolFlags map[string]bool) (positional []string, exitCode int) {
	flagArgs, positional := splitFlexibleArgs(args, boolFlags)
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, 0
		}
		return nil, 2
	}
	return positional, -1
}

func readCredentialPassword(stdin io.Reader, stderr io.Writer, prompt bool) (string, error) {
	if prompt {
		if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			fmt.Fprint(stderr, "SSH password: ")
			raw, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(stderr)
			if err != nil {
				return "", err
			}
			return strings.TrimRight(string(raw), "\r\n"), nil
		}
	}
	reader := bufio.NewReader(stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func runCredentialSet(args []string, stdin io.Reader, stdout, stderr io.Writer, tty bool) int {
	fs := flag.NewFlagSet("credential set", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf credentialFlags
	cf.register(fs, true)
	readStdin := fs.Bool("stdin", false, "read password from standard input")
	positional, exitCode := parseCredentialFlags(fs, args, map[string]bool{"stdin": true})
	if exitCode >= 0 {
		return exitCode
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, "credential set: exactly one credential id is required")
		return 2
	}
	id := positional[0]
	if !ssh.ValidCredentialID(id) {
		fmt.Fprintf(stderr, "credential set: invalid credential id %q (allowed: letters, digits, '.', '_', '-')\n", id)
		return 2
	}
	password, err := readCredentialPassword(stdin, stderr, tty && !*readStdin)
	if err != nil {
		fmt.Fprintf(stderr, "credential set: read password: %v\n", err)
		return 1
	}
	return storeVerifiedCredential(&cf, id, password, stdout, stderr)
}

func runCredentialImport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("credential import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf credentialFlags
	cf.register(fs, true)
	positional, exitCode := parseCredentialFlags(fs, args, nil)
	if exitCode >= 0 {
		return exitCode
	}
	if len(positional) != 2 {
		fmt.Fprintln(stderr, "credential import: credential id and source file are required")
		return 2
	}
	id, srcPath := positional[0], positional[1]
	if !ssh.ValidCredentialID(id) {
		fmt.Fprintf(stderr, "credential import: invalid credential id %q (allowed: letters, digits, '.', '_', '-')\n", id)
		return 2
	}
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		fmt.Fprintf(stderr, "credential import: read %s: %v\n", srcPath, err)
		return 1
	}
	password := strings.TrimRight(string(raw), "\r\n")
	return storeVerifiedCredential(&cf, id, password, stdout, stderr)
}

func storeVerifiedCredential(cf *credentialFlags, id, password string, stdout, stderr io.Writer) int {
	if strings.TrimSpace(cf.host) == "" || strings.TrimSpace(cf.username) == "" {
		fmt.Fprintln(stderr, "credential: --host and --username are required to verify connectivity")
		return 2
	}
	if password == "" {
		fmt.Fprintln(stderr, "credential: password is empty")
		return 1
	}
	cfg, paths, err := loadCredentialConfig(cf.configPath, cf.dataDir, cf.knownHosts)
	if err != nil {
		fmt.Fprintf(stderr, "credential: load config: %v\n", err)
		return 1
	}
	timeout := cfg.SSH.ConnectTimeout.Std()
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+5*time.Second)
	defer cancel()
	err = ssh.VerifyPasswordConnectivity(ctx, ssh.Config{
		ConnectTimeout: timeout,
		KnownHostsPath: paths.KnownHosts,
	}, cf.host, cf.port, cf.username, password, cf.fingerprint, paths.KnownHosts)
	if err != nil {
		fmt.Fprintf(stderr, "credential: connectivity verification failed: %v\n", err)
		return 1
	}
	path, err := writeCredentialFile(paths.CredDir, id, password)
	if err != nil {
		fmt.Fprintf(stderr, "credential: save credential: %v\n", err)
		return 1
	}
	port := cf.port
	if port == 0 {
		port = 22
	}
	fmt.Fprintf(stdout, "credential %q saved to %s (verified %s@%s:%d)\n", id, path, strings.TrimSpace(cf.username), strings.TrimSpace(cf.host), port)
	return 0
}

func writeCredentialFile(dir, id, secret string) (string, error) {
	if !ssh.ValidCredentialID(id) {
		return "", fmt.Errorf("invalid credential id %q", id)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	path := filepath.Join(dir, id)
	tmp, err := os.CreateTemp(dir, ".credential-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.WriteString(secret); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return path, nil
}

func runCredentialRemove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("credential remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf credentialFlags
	cf.register(fs, false)
	positional, exitCode := parseCredentialFlags(fs, args, nil)
	if exitCode >= 0 {
		return exitCode
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, "credential remove: exactly one credential id is required")
		return 2
	}
	id := positional[0]
	if !ssh.ValidCredentialID(id) {
		fmt.Fprintf(stderr, "credential remove: invalid credential id %q\n", id)
		return 2
	}
	_, paths, err := loadCredentialConfig(cf.configPath, cf.dataDir, "")
	if err != nil {
		fmt.Fprintf(stderr, "credential remove: load config: %v\n", err)
		return 1
	}
	path := filepath.Join(paths.CredDir, id)
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(stderr, "credential remove: credential %q not found\n", id)
			return 1
		}
		fmt.Fprintf(stderr, "credential remove: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "credential %q removed\n", id)
	return 0
}

func runCredentialList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("credential list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf credentialFlags
	cf.register(fs, false)
	positional, exitCode := parseCredentialFlags(fs, args, nil)
	if exitCode >= 0 {
		return exitCode
	}
	if len(positional) != 0 {
		fmt.Fprintln(stderr, "credential list: unexpected arguments")
		return 2
	}
	_, paths, err := loadCredentialConfig(cf.configPath, cf.dataDir, "")
	if err != nil {
		fmt.Fprintf(stderr, "credential list: load config: %v\n", err)
		return 1
	}
	entries, err := os.ReadDir(paths.CredDir)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintln(stdout, "no credentials")
			return 0
		}
		fmt.Fprintf(stderr, "credential list: %v\n", err)
		return 1
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if ssh.ValidCredentialID(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		fmt.Fprintln(stdout, "no credentials")
		return 0
	}
	for _, id := range ids {
		fmt.Fprintln(stdout, id)
	}
	return 0
}
