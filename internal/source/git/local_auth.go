package git

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// gitCredentialFillFunc is overridable in tests to avoid invoking the system git binary.
var gitCredentialFillFunc = defaultGitCredentialFill

func buildLocalAuth(ctx context.Context, opts FetchOptions) (transport.AuthMethod, error) {
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		return nil, nil
	}
	if isSSHRepoURL(rawURL) {
		return buildLocalSSHAuth(rawURL, opts)
	}
	if isHTTPRepoURL(rawURL) {
		return buildLocalHTTPAuth(ctx, rawURL)
	}
	return nil, nil
}

func isSSHRepoURL(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	if strings.HasPrefix(lower, "ssh://") {
		return true
	}
	if strings.Contains(rawURL, "://") {
		return false
	}
	// SCP-style Git URL: [user@]host:path (exclude Windows drive letters or local paths).
	colonIdx := strings.IndexByte(rawURL, ':')
	if colonIdx <= 1 {
		return false
	}
	hostPart := rawURL[:colonIdx]
	return !strings.ContainsAny(hostPart, `/\`)
}

func isHTTPRepoURL(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

func sshUserFromURL(rawURL, fallback string) string {
	if u := strings.TrimSpace(fallback); u != "" {
		return u
	}
	if strings.Contains(rawURL, "://") {
		if parsed, err := url.Parse(rawURL); err == nil && parsed.User != nil && parsed.User.Username() != "" {
			return parsed.User.Username()
		}
	} else if atIdx := strings.IndexByte(rawURL, '@'); atIdx > 0 {
		return rawURL[:atIdx]
	}
	return "git"
}

func buildLocalSSHAuth(rawURL string, opts FetchOptions) (transport.AuthMethod, error) {
	user := sshUserFromURL(rawURL, opts.SSHUser)
	hostKeyCB, err := resolveLocalKnownHosts(opts)
	if err != nil {
		return nil, err
	}

	if keyFile := strings.TrimSpace(opts.SSHKeyFile); keyFile != "" {
		pubKeys, err := gitssh.NewPublicKeysFromFile(user, keyFile, opts.SSHKeyPassword)
		if err != nil {
			return nil, fmt.Errorf("git: loading ssh key %q: %w", keyFile, err)
		}
		if hostKeyCB != nil {
			pubKeys.HostKeyCallback = hostKeyCB
		}
		return pubKeys, nil
	}

	if strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK")) != "" {
		agentAuth, err := gitssh.NewSSHAgentAuth(user)
		if err == nil {
			if hostKeyCB != nil {
				agentAuth.HostKeyCallback = hostKeyCB
			}
			return agentAuth, nil
		}
	}

	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		for _, candidate := range []string{"id_ed25519", "id_rsa"} {
			keyPath := filepath.Join(home, ".ssh", candidate)
			if _, statErr := os.Stat(keyPath); statErr != nil {
				continue
			}
			pubKeys, keyErr := gitssh.NewPublicKeysFromFile(user, keyPath, opts.SSHKeyPassword)
			if keyErr != nil {
				continue
			}
			if hostKeyCB != nil {
				pubKeys.HostKeyCallback = hostKeyCB
			}
			return pubKeys, nil
		}
	}

	return nil, nil
}

func resolveLocalKnownHosts(opts FetchOptions) (gossh.HostKeyCallback, error) {
	if len(opts.KnownHosts) > 0 {
		return hostKeyCallbackFromBytes(opts.KnownHosts)
	}
	if opts.InsecureIgnoreHostKey {
		return gossh.InsecureIgnoreHostKey(), nil
	}
	if khFile := strings.TrimSpace(opts.KnownHostsFile); khFile != "" {
		cb, err := knownhosts.New(khFile)
		if err != nil {
			return nil, fmt.Errorf("git: loading known_hosts %q: %w", khFile, err)
		}
		return cb, nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		defaultKH := filepath.Join(home, ".ssh", "known_hosts")
		if _, statErr := os.Stat(defaultKH); statErr == nil {
			if cb, khErr := knownhosts.New(defaultKH); khErr == nil {
				return cb, nil
			}
		}
	}
	return nil, nil
}

func buildLocalHTTPAuth(ctx context.Context, rawURL string) (transport.AuthMethod, error) {
	if tok := strings.TrimSpace(os.Getenv("KILN_GIT_TOKEN")); tok != "" {
		return &githttp.TokenAuth{Token: tok}, nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" {
		return nil, nil
	}
	username, password, ok := gitCredentialFillFunc(ctx, parsed)
	if !ok || (username == "" && password == "") {
		return nil, nil
	}
	return &githttp.BasicAuth{
		Username: username,
		Password: password,
	}, nil
}

func defaultGitCredentialFill(ctx context.Context, parsed *url.URL) (username, password string, ok bool) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return "", "", false
	}

	var inBuf bytes.Buffer
	fmt.Fprintf(&inBuf, "protocol=%s\n", parsed.Scheme)
	fmt.Fprintf(&inBuf, "host=%s\n", parsed.Host)
	if p := strings.TrimPrefix(parsed.Path, "/"); p != "" {
		fmt.Fprintf(&inBuf, "path=%s\n", p)
	}
	inBuf.WriteByte('\n')

	cmd := exec.CommandContext(ctx, gitBin, "credential", "fill")
	cmd.Stdin = &inBuf
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", "", false
	}

	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		key, val, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		switch key {
		case "username":
			username = val
		case "password":
			password = val
		}
	}
	return username, password, username != "" || password != ""
}
