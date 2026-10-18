package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/joshgriffith1124/strawboss/internal/slots"
)

func TestRunModels(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Write([]byte(`{"data":[{"id":"m1"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	stateDir := t.TempDir()
	modelsPath := filepath.Join(stateDir, "models.toml")
	toml := "[models.fast]\n" +
		"endpoint = \"" + up.URL + "\"\n" +
		"model = \"m1\"\n" +
		"harness = \"dsh\"\n" +
		"tier = 1\n" +
		"max_concurrent = 2\n" +
		"\n" +
		"[models.slow]\n" +
		"endpoint = \"http://127.0.0.1:1/v1\"\n" +
		"model = \"m2\"\n" +
		"harness = \"dsh\"\n" +
		"tier = 2\n"
	if err := os.WriteFile(modelsPath, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := runModels([]string{"--state-dir", stateDir, "--models", modelsPath}, &out); err != nil {
		t.Fatalf("runModels: %v", err)
	}
	got := out.String()
	for _, want := range []string{"up", "DOWN (endpoint unreachable)", "slots 0/2 busy", "tier 1"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}

	release, ok, err := slots.TryAcquire(filepath.Join(stateDir, "slots"), "fast", 2)
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	if !ok {
		t.Fatal("expected a free slot")
	}
	defer release()

	out.Reset()
	if err := runModels([]string{"--state-dir", stateDir, "--models", modelsPath}, &out); err != nil {
		t.Fatalf("runModels (slot held): %v", err)
	}
	if !strings.Contains(out.String(), "slots 1/2 busy") {
		t.Errorf("output missing %q:\n%s", "slots 1/2 busy", out.String())
	}
}

// modelJSON mirrors the --json object shape; Metered is a pointer so a
// missing field is distinguishable from a false one.
type modelJSON struct {
	Name    string `json:"name"`
	Tier    int    `json:"tier"`
	Up      bool   `json:"up"`
	Reason  string `json:"reason"`
	Busy    int    `json:"busy"`
	Slots   int    `json:"slots"`
	Model   string `json:"model"`
	Metered *bool  `json:"metered"`
}

func boolPtr(b bool) *bool { return &b }

func TestRunModelsJSON(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Write([]byte(`{"data":[{"id":"m1"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	toml := "[models.fast]\n" +
		"endpoint = \"" + up.URL + "\"\n" +
		"model = \"m1\"\n" +
		"harness = \"dsh\"\n" +
		"tier = 1\n" +
		"max_concurrent = 2\n" +
		"\n" +
		"[models.slow]\n" +
		"endpoint = \"http://127.0.0.1:1/v1\"\n" +
		"model = \"m2\"\n" +
		"harness = \"dsh\"\n" +
		"tier = 2\n" +
		"\n" +
		"[models.plain]\n" +
		"endpoint = \"" + up.URL + "\"\n" +
		"model = \"m1\"\n" +
		"harness = \"dsh\"\n" +
		"tier = 3\n"

	cases := []struct {
		name     string
		holdSlot bool
		want     []modelJSON
		wantText string
	}{
		{
			name: "idle",
			want: []modelJSON{
				{Name: "fast", Tier: 1, Up: true, Reason: "", Busy: 0, Slots: 2, Model: "m1", Metered: boolPtr(false)},
				{Name: "slow", Tier: 2, Up: false, Reason: "endpoint unreachable", Busy: 0, Slots: 0, Model: "m2", Metered: boolPtr(false)},
				{Name: "plain", Tier: 3, Up: true, Reason: "", Busy: 0, Slots: 0, Model: "m1", Metered: boolPtr(false)},
			},
			wantText: "fast   tier 1  up  slots 0/2 busy  m1\n" +
				"slow   tier 2  DOWN (endpoint unreachable)  m2\n" +
				"plain  tier 3  up  m1\n",
		},
		{
			name:     "slot held",
			holdSlot: true,
			want: []modelJSON{
				{Name: "fast", Tier: 1, Up: true, Reason: "", Busy: 1, Slots: 2, Model: "m1", Metered: boolPtr(false)},
				{Name: "slow", Tier: 2, Up: false, Reason: "endpoint unreachable", Busy: 0, Slots: 0, Model: "m2", Metered: boolPtr(false)},
				{Name: "plain", Tier: 3, Up: true, Reason: "", Busy: 0, Slots: 0, Model: "m1", Metered: boolPtr(false)},
			},
			wantText: "fast   tier 1  up  slots 1/2 busy  m1\n" +
				"slow   tier 2  DOWN (endpoint unreachable)  m2\n" +
				"plain  tier 3  up  m1\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			modelsPath := filepath.Join(stateDir, "models.toml")
			if err := os.WriteFile(modelsPath, []byte(toml), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.holdSlot {
				release, ok, err := slots.TryAcquire(filepath.Join(stateDir, "slots"), "fast", 2)
				if err != nil {
					t.Fatalf("TryAcquire: %v", err)
				}
				if !ok {
					t.Fatal("expected a free slot")
				}
				defer release()
			}

			var out strings.Builder
			if err := runModels([]string{"--state-dir", stateDir, "--models", modelsPath, "--json"}, &out); err != nil {
				t.Fatalf("runModels --json: %v", err)
			}
			raw := out.String()
			if !strings.HasSuffix(raw, "\n") {
				t.Errorf("JSON output does not end in a newline: %q", raw)
			}
			if !strings.Contains(raw, "\n  {\n    \"name\": \"fast\",") {
				t.Errorf("JSON is not indented with two spaces:\n%s", raw)
			}
			var got []modelJSON
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatalf("decode JSON: %v\n%s", err, raw)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("JSON mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
			}

			out.Reset()
			if err := runModels([]string{"--state-dir", stateDir, "--models", modelsPath}, &out); err != nil {
				t.Fatalf("runModels: %v", err)
			}
			if out.String() != tc.wantText {
				t.Errorf("text output changed:\ngot:  %q\nwant: %q", out.String(), tc.wantText)
			}
		})
	}
}
