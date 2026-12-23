package native

import (
	"net/url"
	"strings"
)

// ccdtInvocation starts `ccdt acp` without proxies that carry credentials.
// ccdt keeps only the host and port of HTTPS_PROXY and never sends
// Proxy-Authorization, so the Desktop's authenticated runtime relay answers
// every CONNECT with 407 and ccdt reports that the system proxy refused the
// connection. Without such a proxy ccdt connects to its service directly.
func ccdtInvocation(program string, leading []string, env map[string]string) Invocation {
	invocation := profileInvocation(program, leading, env)
	invocation.Env = withoutCredentialedProxies(invocation.Env)
	return invocation
}

func withoutCredentialedProxies(env []string) []string {
	if env == nil {
		return nil
	}
	kept := make([]string, 0, len(env))
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY":
			if parsed, err := url.Parse(value); err == nil && parsed.User != nil {
				continue
			}
		}
		kept = append(kept, entry)
	}
	return kept
}
