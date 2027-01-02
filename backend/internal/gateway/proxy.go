package gateway

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type EgressProxyConfig struct {
	AllowedHosts   []string
	SecretMappings map[string]string // placeholder token -> real secret (never enters sandbox)
	Transport      http.RoundTripper
}

type EgressProxy struct {
	allowedHosts   map[string]struct{}
	secretMappings map[string]string
	transport      http.RoundTripper

	allowedCount atomic.Int64
	blockedCount atomic.Int64
	injectedHits atomic.Int64
}

func NewEgressProxy(cfg EgressProxyConfig) *EgressProxy {
	allowed := make(map[string]struct{}, len(cfg.AllowedHosts))
	for _, h := range cfg.AllowedHosts {
		allowed[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	secrets := make(map[string]string, len(cfg.SecretMappings))
	for k, v := range cfg.SecretMappings {
		secrets[k] = v
	}
	tr := cfg.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	return &EgressProxy{
		allowedHosts:   allowed,
		secretMappings: secrets,
		transport:      tr,
	}
}

func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}

	host := extractHostname(r)
	if _, ok := p.allowedHosts[host]; !ok {
		p.blockedCount.Add(1)
		http.Error(w, "egress blocked: host not in allowlist", http.StatusForbidden)
		return
	}
	p.allowedCount.Add(1)

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""

	// Substitute placeholder tokens in request headers without exposing real secrets inside sandbox.
	for k, vals := range outReq.Header {
		for i, v := range vals {
			replaced, changed := p.replaceSecrets(v)
			if changed {
				outReq.Header[k][i] = replaced
				p.injectedHits.Add(1)
			}
		}
	}

	// Substitute placeholder tokens in small request bodies if present.
	if r.Body != nil {
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err == nil && len(bodyBytes) > 0 {
			replaced, changed := p.replaceSecrets(string(bodyBytes))
			if changed {
				p.injectedHits.Add(1)
				outReq.Body = io.NopCloser(bytes.NewBufferString(replaced))
				outReq.ContentLength = int64(len(replaced))
			} else {
				outReq.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				outReq.ContentLength = int64(len(bodyBytes))
			}
		}
	}

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		http.Error(w, "egress upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *EgressProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	targetAddr := r.Host
	if targetAddr == "" {
		targetAddr = r.URL.Host
	}
	host := extractHostname(r)
	if _, ok := p.allowedHosts[host]; !ok {
		p.blockedCount.Add(1)
		http.Error(w, "egress CONNECT blocked: host not in allowlist", http.StatusForbidden)
		return
	}

	upstreamConn, err := net.DialTimeout("tcp", targetAddr, 10*time.Second)
	if err != nil {
		http.Error(w, "egress CONNECT upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hijacker.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		return
	}

	p.allowedCount.Add(1)
	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstreamConn, clientBuf)
		if tc, ok := upstreamConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upstreamConn)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
	_ = upstreamConn.Close()
	_ = clientConn.Close()
}

func extractHostname(r *http.Request) string {
	host := strings.ToLower(r.URL.Hostname())
	if host != "" {
		return host
	}
	raw := r.Host
	if h, _, err := net.SplitHostPort(raw); err == nil {
		return strings.ToLower(h)
	}
	return strings.ToLower(raw)
}

func (p *EgressProxy) replaceSecrets(input string) (string, bool) {
	out := input
	changed := false
	for placeholder, secret := range p.secretMappings {
		if strings.Contains(out, placeholder) {
			out = strings.ReplaceAll(out, placeholder, secret)
			changed = true
		}
	}
	return out, changed
}

func (p *EgressProxy) Metrics() (allowed, blocked, injected int64) {
	return p.allowedCount.Load(), p.blockedCount.Load(), p.injectedHits.Load()
}
