package live

import (
	"math"
	"testing"
)

func TestParseSlotRates(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		want   float64
		decode int
		ok     bool
	}{
		{
			name:   "Basalt sample, one decoding",
			body:   `[{"id":0,"state":"decoding","is_processing":true,"generated":105,"tok_s":300.7,"model":"qwen4-35b-a3b"},{"id":1,"state":"idle","is_processing":false,"generated":0,"tok_s":0.0}]`,
			want:   300.7,
			decode: 1,
			ok:     true,
		},
		{
			name:   "two decoding slots sum",
			body:   `[{"id":0,"state":"decoding","is_processing":true,"tok_s":120.5},{"id":1,"state":"decoding","is_processing":true,"tok_s":80.25}]`,
			want:   200.75,
			decode: 2,
			ok:     true,
		},
		{
			name:   "all idle",
			body:   `[{"id":0,"state":"idle","is_processing":false,"generated":0,"tok_s":0.0},{"id":1,"state":"idle","is_processing":false,"generated":0,"tok_s":0.0}]`,
			want:   0,
			decode: 0,
			ok:     true,
		},
		{
			name:   "llama.cpp-shaped array without tok_s",
			body:   `[{"id":0,"id_task":-1,"n_ctx":4096,"speculative":false,"is_processing":true,"n_past":0,"n_prompt_tokens":5}]`,
			want:   0,
			decode: 0,
			ok:     false,
		},
		{
			name:   "garbage is not JSON",
			body:   `not a slot listing`,
			want:   0,
			decode: 0,
			ok:     false,
		},
		{
			name:   "empty array is a valid idle listing",
			body:   `[]`,
			want:   0,
			decode: 0,
			ok:     true,
		},
		{
			name:   "object instead of array",
			body:   `{"tok_s":12.5}`,
			want:   0,
			decode: 0,
			ok:     false,
		},
		{
			name:   "is_processing with positive tok_s counts",
			body:   `[{"id":0,"state":"prefill","is_processing":true,"tok_s":42.0}]`,
			want:   42,
			decode: 1,
			ok:     true,
		},
		{
			name:   "non-numeric tok_s is not Basalt",
			body:   `[{"id":0,"state":"decoding","tok_s":"fast"}]`,
			want:   0,
			decode: 0,
			ok:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, decoding, ok := parseSlotRates([]byte(tt.body))
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			if decoding != tt.decode {
				t.Errorf("decoding = %d, want %d", decoding, tt.decode)
			}
			if math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("tokS = %v, want %v", got, tt.want)
			}
		})
	}
}
