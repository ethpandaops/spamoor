package frametx

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/ethpandaops/spamoor/txtypes"
)

func TestResolveExtensions(t *testing.T) {
	tests := []struct {
		name       string
		envelope   string
		detected   txtypes.FrameExtensions
		want       txtypes.FrameExtensions
		wantErr    bool
		wantWarn   bool
		warnSubstr string
	}{
		{
			name:     "auto adopts base chain",
			envelope: "auto",
			detected: 0,
			want:     0,
		},
		{
			name:     "auto adopts keyed chain",
			envelope: "auto",
			detected: txtypes.FrameExtKeyedNonces,
			want:     txtypes.FrameExtKeyedNonces,
		},
		{
			name:     "pinned base on base chain",
			envelope: "base",
			detected: 0,
			want:     0,
		},
		{
			name:     "pinned keyed on keyed chain",
			envelope: "keyed",
			detected: txtypes.FrameExtKeyedNonces,
			want:     txtypes.FrameExtKeyedNonces,
		},
		{
			name:     "pinned full on keyed chain",
			envelope: "full",
			detected: txtypes.FrameExtKeyedNonces,
			want:     txtypes.FrameExtAll,
		},
		{
			name:     "pinned keyed on base chain errors",
			envelope: "keyed",
			detected: 0,
			wantErr:  true,
		},
		{
			name:     "pinned full on base chain errors",
			envelope: "full",
			detected: 0,
			wantErr:  true,
		},
		{
			name:       "pinned base on keyed chain warns about 32/128 gas delta",
			envelope:   "base",
			detected:   txtypes.FrameExtKeyedNonces,
			want:       0,
			wantWarn:   true,
			warnSubstr: "+32 intrinsic / +128 floor gas",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pinned, autoDetect, err := ParseEnvelope(tc.envelope)
			if err != nil {
				t.Fatalf("ParseEnvelope(%q): %v", tc.envelope, err)
			}

			var logBuf bytes.Buffer
			logger := logrus.New()
			logger.SetOutput(&logBuf)
			logger.SetLevel(logrus.DebugLevel)

			got, err := ResolveExtensions(pinned, autoDetect, tc.detected, logger)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got extensions %s", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != tc.want {
				t.Fatalf("ResolveExtensions = %s, want %s", got, tc.want)
			}

			logs := logBuf.String()
			hasWarn := strings.Contains(logs, "level=warning")
			if hasWarn != tc.wantWarn {
				t.Fatalf("warning logged = %v, want %v (logs: %s)", hasWarn, tc.wantWarn, logs)
			}

			if tc.warnSubstr != "" && !strings.Contains(logs, tc.warnSubstr) {
				t.Fatalf("warning missing %q (logs: %s)", tc.warnSubstr, logs)
			}
		})
	}
}
