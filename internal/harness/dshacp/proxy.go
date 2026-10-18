package dshacp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// sglang's OpenAI-compatible streams diverge from DeepSeek's wire in one
// way that breaks dsh's translator: follow-up tool_calls delta chunks
// carry EXPLICIT null id/name fields where DeepSeek omits the keys, and
// the adapter's `!== undefined` merge lets those nulls overwrite the real
// values from the first chunk — every tool call then fails as
// `unknown tool ""` (details in docs/NOTES.md). Until that's fixed
// upstream, each worker's LLM
// traffic runs through a local reverse proxy that deletes null id/type/
// function.name fields from tool_calls entries in SSE data chunks;
// everything else streams through unchanged.
//
// Since dsh 0.2 workers speak Anthropic Messages (/v1/messages), where the
// proxy also normalizes the thinking request shape (see fixThinking) and
// forces a configured temperature.

// Transport dials LLM endpoints IPv4-first, walking the whole address
// list: LAN model hosts accumulate stale AAAA/hosts entries on boxes with
// no global v6 route, and Go's default dial surfaces the dead v6 instead
// of falling through to the working v4. Shared with the TUI's endpoint
// reachability probe.
var Transport = &http.Transport{
	Proxy:       http.ProxyFromEnvironment,
	DialContext: v4FirstDialContext,
}

func v4FirstDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ordered := make([]net.IPAddr, 0, len(ips))
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			ordered = append(ordered, ip)
		}
	}
	for _, ip := range ips {
		if ip.IP.To4() == nil {
			ordered = append(ordered, ip)
		}
	}
	d := &net.Dialer{Timeout: 5 * time.Second}
	var firstErr error
	for _, ip := range ordered {
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no addresses for %s", host)
	}
	return nil, firstErr
}

// llmProxy is one worker's translating reverse proxy.
type llmProxy struct {
	srv      *http.Server
	ln       net.Listener
	upstream *url.URL
	// temperature, when set, is written into every chat-completions or
	// messages request body: dsh's adapter has no temperature setting,
	// and a server left to the model's generation_config samples GLM at
	// 1.0.
	temperature *float64
}

// startLLMProxy listens on a random localhost port, forwarding to the
// model endpoint base URL.
func startLLMProxy(endpoint string) (*llmProxy, error) {
	up, err := url.Parse(strings.TrimRight(endpoint, "/"))
	if err != nil {
		return nil, fmt.Errorf("llm proxy: parsing endpoint %q: %w", endpoint, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("llm proxy: %w", err)
	}
	p := &llmProxy{ln: ln, upstream: up}
	p.srv = &http.Server{Handler: p}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// URL is the base URL workers should use in place of the endpoint.
func (p *llmProxy) URL() string {
	return "http://" + p.ln.Addr().String()
}

func (p *llmProxy) Close() { _ = p.srv.Close() }

func (p *llmProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out := *r.URL
	out.Scheme = p.upstream.Scheme
	out.Host = p.upstream.Host
	out.Path = p.upstream.Path + r.URL.Path
	// dsh's Messages adapter appends /v1/messages to its base URL (the
	// proxy root), while models.toml endpoints conventionally end in /v1:
	// don't double the segment.
	if base, ok := strings.CutSuffix(p.upstream.Path, "/v1"); ok && strings.HasPrefix(r.URL.Path, "/v1/") {
		out.Path = base + r.URL.Path
	}
	body := io.Reader(r.Body)
	length := r.ContentLength
	chat := strings.HasSuffix(r.URL.Path, "/chat/completions")
	messages := strings.HasSuffix(r.URL.Path, "/messages")
	if r.Method == http.MethodPost && (messages || (chat && p.temperature != nil)) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if p.temperature != nil {
			raw = setTemperature(raw, *p.temperature)
		}
		if messages {
			raw = fixThinking(raw)
		}
		body, length = strings.NewReader(string(raw)), int64(len(raw))
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, out.String(), body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	req.Header = r.Header.Clone()
	req.ContentLength = length
	req.Header.Del("Content-Length")
	resp, err := Transport.RoundTrip(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}

	// SSE: forward line by line, rewriting data chunks and flushing per
	// line so streaming latency survives the hop.
	w.Header().Del("Content-Length") // rewrites change the length
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			line = "data: " + scrubToolCallNulls(strings.TrimSpace(data))
		}
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// setTemperature returns the request body with "temperature" set to t,
// replacing any value the client sent. A body that is not a JSON object
// passes through unchanged (the server will reject it on its own terms).
func setTemperature(body []byte, t float64) []byte {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return body
	}
	val, _ := json.Marshal(t)
	obj["temperature"] = val
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// fixThinking rewrites a Messages request's budget-less
// `thinking: {type: "enabled"}` to `{type: "adaptive"}`. dsh's adapter
// sends the former with the effort in output_config.effort (DeepSeek's
// API accepts it); Anthropic-faithful servers (the GX10's tensorfold
// build) reject it with "thinking.budget_tokens must be positive", and
// accept adaptive + effort, reasoning as asked. Anything else — disabled,
// an explicit budget, no thinking field, a non-object body — passes
// through unchanged.
func fixThinking(body []byte) []byte {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil || obj["thinking"] == nil {
		return body
	}
	var th map[string]json.RawMessage
	if json.Unmarshal(obj["thinking"], &th) != nil || th == nil || th["budget_tokens"] != nil {
		return body
	}
	var typ string
	if json.Unmarshal(th["type"], &typ) != nil || typ != "enabled" {
		return body
	}
	th["type"] = json.RawMessage(`"adaptive"`)
	val, err := json.Marshal(th)
	if err != nil {
		return body
	}
	obj["thinking"] = val
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

// scrubToolCallNulls deletes null id/type/function/function.name fields
// from tool_calls entries in one SSE chunk payload. Anything unparseable
// (including "[DONE]") passes through unchanged.
func scrubToolCallNulls(payload string) string {
	var chunk map[string]json.RawMessage
	if json.Unmarshal([]byte(payload), &chunk) != nil || chunk["choices"] == nil {
		return payload
	}
	var choices []map[string]any
	if json.Unmarshal(chunk["choices"], &choices) != nil {
		return payload
	}
	changed := false
	for _, choice := range choices {
		delta, _ := choice["delta"].(map[string]any)
		calls, _ := delta["tool_calls"].([]any)
		for _, c := range calls {
			call, _ := c.(map[string]any)
			for _, key := range []string{"id", "type", "function"} {
				if v, present := call[key]; present && v == nil {
					delete(call, key)
					changed = true
				}
			}
			if fn, _ := call["function"].(map[string]any); fn != nil {
				for _, key := range []string{"name", "arguments"} {
					if v, present := fn[key]; present && v == nil {
						delete(fn, key)
						changed = true
					}
				}
			}
		}
	}
	if !changed {
		return payload
	}
	rewritten, err := json.Marshal(choices)
	if err != nil {
		return payload
	}
	chunk["choices"] = rewritten
	out, err := json.Marshal(chunk)
	if err != nil {
		return payload
	}
	return string(out)
}
