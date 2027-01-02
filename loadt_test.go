package runn

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k1LoW/runn/internal/scope"
	"github.com/k1LoW/runn/testutil"
	"github.com/ryo-yamaoka/otchkiss"
	"github.com/ryo-yamaoka/otchkiss/setting"
	"github.com/samber/lo"
)

func TestLoadt(t *testing.T) {
	tests := []struct {
		in        string
		concarent int
	}{
		{"testdata/book/include_main.yml", 2},
		{"testdata/book/http_sleep.yml", 2},
	}
	hs := testutil.HTTPServer(t)
	t.Setenv("TEST_HTTP_ENDPOINT", hs.URL)
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			opts := []Option{
				Scopes(scope.AllowRunExec),
			}
			o, err := Load(tt.in, opts...)
			if err != nil {
				t.Error(err)
			}
			// A run is counted only if it finishes after the warm-up goroutine wakes, so a window
			// of a few microseconds fails whenever that wake-up is late. http_sleep.yml still
			// outlasts this window, so runs in flight at the deadline are still covered.
			s, err := setting.New(tt.concarent, 0, 500*time.Millisecond, 100*time.Millisecond)
			if err != nil {
				t.Error(err)
			}
			ot, err := otchkiss.FromConfig(o, s, 100_000_000)
			if err != nil {
				t.Error(err)
			}
			if err := ot.Start(context.Background()); err != nil {
				t.Error(err)
			}

			if ot.Result.Succeeded() == 0 {
				t.Error("no succeeded")
			}
			if ot.Result.Failed() != 0 {
				t.Error("some failed")
			}
		})
	}
}

func TestLoadtIndex(t *testing.T) {
	tests := []struct {
		in        string
		concarent int
	}{
		{"testdata/book/http_index.yml", 2},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			hs, hr := testutil.HTTPServerAndRouter(t)
			t.Setenv("TEST_HTTP_ENDPOINT", hs.URL)
			opts := []Option{
				Scopes(scope.AllowRunExec),
			}
			opn, err := Load(tt.in, opts...)
			if err != nil {
				t.Fatal(err)
			}
			s, err := setting.New(tt.concarent, 0, 100*time.Millisecond, 0) // zero warmup
			if err != nil {
				t.Error(err)
			}
			ot, err := otchkiss.FromConfig(opn, s, 100_000_000)
			if err != nil {
				t.Error(err)
			}
			if err := ot.Start(context.Background()); err != nil {
				t.Error(err)
			}

			idx := opn.runNIndex.Load()
			if idx+1 != ot.Result.Succeeded()+ot.Result.Failed() {
				t.Errorf("want %d, got %d", idx+1, ot.Result.Succeeded()+ot.Result.Failed())
			}

			requestPaths := lo.Uniq(lo.Map(hr.Requests(), func(r *http.Request, _ int) string {
				return r.URL.Path
			}))

			if len(requestPaths) != int(idx+1) {
				t.Errorf("want %d, got %d", idx+1, len(requestPaths))
			}
		})
	}
}

func TestCheckThreshold(t *testing.T) {
	tests := []struct {
		lr        *loadtResult
		threshold string
		wantErr   bool
	}{
		{&loadtResult{}, "", false},
		{&loadtResult{succeeded: 11}, "succeeded > 10", false},
		{&loadtResult{failed: 10}, "failed < 10", true},
	}
	for _, tt := range tests {
		t.Run(tt.threshold, func(t *testing.T) {
			err := tt.lr.CheckThreshold(tt.threshold)
			if err != nil {
				if tt.wantErr {
					return
				}
				t.Errorf("got err: %s", err)
			}
			if tt.wantErr {
				t.Error("want error")
			}
		})
	}
}

func TestLoadtResultReport(t *testing.T) {
	lr := &loadtResult{
		succeeded: 100,
		failed:    5,
		errorRate: 5.0,
		rps:       10.5,
		max:       0.5,
		min:       0.01,
		avg:       0.1,
		p50:       0.08,
		p90:       0.2,
		p95:       0.25,
		p99:       0.4,
		duration:  10 * time.Second,
	}

	var buf bytes.Buffer
	if err := lr.Report(&buf); err != nil {
		t.Fatalf("Report() error = %v", err)
	}

	output := buf.String()

	if !strings.Contains(output, "p(90)=200.0ms") {
		t.Errorf("Report output should contain p(90)=200.0ms")
	}
	if !strings.Contains(output, "p(95)=250.0ms") {
		t.Errorf("Report output should contain p(95)=250.0ms")
	}

	if !strings.Contains(output, "p(99)=400.0ms") {
		t.Errorf("Report output should contain p(99)=400.0ms")
	}
}
