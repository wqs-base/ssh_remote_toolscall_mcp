package ssh

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh/knownhosts"
)

// knownHostKeyAlgorithms inspects known_hosts and returns the host key
// algorithms present for host:port. Restricting the client's offered
// algorithms to key types already trusted for the host mirrors OpenSSH: if
// known_hosts only records an ED25519 key, the client negotiates ED25519
// instead of failing on an unlisted ECDSA key offered by the server.
//
// It returns nil when no matching entry exists (the strict callback will then
// reject the host as unknown).
func knownHostKeyAlgorithms(knownHostsPath, host string, port int) []string {
	f, err := os.Open(knownHostsPath)
	if err != nil {
		return nil
	}
	defer f.Close()

	normalized := knownhosts.Normalize(net.JoinHostPort(host, strconv.Itoa(port)))
	var algos []string
	seen := map[string]bool{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "@") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if !knownHostsLineMatches(fields[0], normalized) {
			continue
		}
		for _, algo := range algorithmsForKeyType(fields[1]) {
			if !seen[algo] {
				seen[algo] = true
				algos = append(algos, algo)
			}
		}
	}
	return algos
}

func algorithmsForKeyType(keyType string) []string {
	switch keyType {
	case "ssh-rsa":
		return []string{"rsa-sha2-512", "rsa-sha2-256", "ssh-rsa"}
	default:
		return []string{keyType}
	}
}

func knownHostsLineMatches(hostField, normalizedHost string) bool {
	matched := false
	for _, pattern := range strings.Split(hostField, ",") {
		negated := strings.HasPrefix(pattern, "!")
		if negated {
			pattern = strings.TrimPrefix(pattern, "!")
		}
		hit := knownHostsPatternMatches(pattern, normalizedHost)
		if hit && negated {
			return false
		}
		if hit && !negated {
			matched = true
		}
	}
	return matched
}

func knownHostsPatternMatches(pattern, host string) bool {
	if strings.HasPrefix(pattern, "|1|") {
		parts := strings.Split(pattern, "|")
		if len(parts) != 4 {
			return false
		}
		salt, err1 := base64.StdEncoding.DecodeString(parts[2])
		want, err2 := base64.StdEncoding.DecodeString(parts[3])
		if err1 != nil || err2 != nil {
			return false
		}
		mac := hmac.New(sha1.New, salt)
		mac.Write([]byte(host))
		return hmac.Equal(mac.Sum(nil), want)
	}
	return wildcardMatch(strings.ToLower(pattern), strings.ToLower(host))
}

// wildcardMatch matches host patterns where '*' matches any sequence and '?'
// matches a single character. Brackets and other characters are literal (host
// patterns such as "[host]:2222" must not be interpreted as character classes).
func wildcardMatch(pattern, s string) bool {
	p := []rune(pattern)
	t := []rune(s)
	pi, ti := 0, 0
	star := -1
	mark := 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			pi++
			ti++
		case pi < len(p) && p[pi] == '*':
			star = pi
			mark = ti
			pi++
		case star != -1:
			pi = star + 1
			mark++
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
