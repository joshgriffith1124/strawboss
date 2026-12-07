package live

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// parseSlotRates reads a Basalt-style /slots body: a JSON array of slot
// objects carrying live decode counters (state, is_processing, generated,
// tok_s). It sums tok_s over slots that are actually decoding — state
// "decoding", or is_processing with a positive tok_s — and counts them.
//
// ok is false when the body is not an array or no element carries a numeric
// tok_s field: llama.cpp's own /slots has different fields (no tok_s), so
// the caller must fall back to usage-delta rates. An empty array is a valid
// Basalt shape with no slots: (0, 0, true) — the server answered, nothing is
// decoding.
func parseSlotRates(body []byte) (tokS float64, decoding int, ok bool) {
	trimmed := bytes.TrimSpace(body)
	// json.Unmarshal into a slice accepts "null" without error, so check
	// the shape's first byte: a non-array body is not a slot listing.
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return 0, 0, false
	}
	var slots []json.RawMessage
	if err := json.Unmarshal(trimmed, &slots); err != nil {
		return 0, 0, false
	}
	if len(slots) == 0 {
		return 0, 0, true
	}
	sawTokS := false
	for _, raw := range slots {
		var slot map[string]json.RawMessage
		if err := json.Unmarshal(raw, &slot); err != nil {
			continue // not an object — ignore, still looking for a rate
		}
		rawTok, has := slot["tok_s"]
		if !has {
			continue
		}
		var p *float64
		if err := json.Unmarshal(rawTok, &p); err != nil || p == nil {
			continue // null/non-numeric tok_s does not make this Basalt
		}
		sawTokS = true
		rate := *p
		var state string
		_ = json.Unmarshal(slot["state"], &state)
		var processing bool
		_ = json.Unmarshal(slot["is_processing"], &processing)
		if state == "decoding" || (processing && rate > 0) {
			tokS += rate
			decoding++
		}
	}
	if !sawTokS {
		return 0, 0, false
	}
	return tokS, decoding, true
}

// fetchSlotRates GETs <metrics>/slots once and parses its live decode rate.
// A dead endpoint, a slow one, or a non-Basalt body is (0, 0, false): the
// caller falls back to usage deltas, never crashes.
func fetchSlotRates(ctx context.Context, client *http.Client, metrics string) (float64, int, bool) {
	url := strings.TrimRight(metrics, "/") + "/slots"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, 0, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, 0, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, 0, false
	}
	return parseSlotRates(body)
}
