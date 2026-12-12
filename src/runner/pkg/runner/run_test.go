package runner

import (
	"testing"
	"time"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

func TestEffectiveStartupTimeout(t *testing.T) {
	tests := []struct {
		name           string
		defaultTimeout time.Duration
		desc           *systemtestpb.FixtureDescription
		want           time.Duration
	}{
		{
			name:           "fixture timeout overrides smaller default",
			defaultTimeout: 60 * time.Second,
			desc:           &systemtestpb.FixtureDescription{StartupTimeoutSeconds: 300},
			want:           300 * time.Second,
		},
		{
			name:           "smaller fixture timeout keeps default",
			defaultTimeout: 300 * time.Second,
			desc:           &systemtestpb.FixtureDescription{StartupTimeoutSeconds: 60},
			want:           300 * time.Second,
		},
		{
			name:           "unset fixture timeout keeps default",
			defaultTimeout: 120 * time.Second,
			desc:           &systemtestpb.FixtureDescription{},
			want:           120 * time.Second,
		},
		{
			name:           "nil description keeps default",
			defaultTimeout: 120 * time.Second,
			desc:           nil,
			want:           120 * time.Second,
		},
		{
			name:           "fixture timeout applies when default is zero",
			defaultTimeout: 0,
			desc:           &systemtestpb.FixtureDescription{StartupTimeoutSeconds: 180},
			want:           180 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := effectiveStartupTimeout(tc.defaultTimeout, tc.desc)
			if got != tc.want {
				t.Errorf("effectiveStartupTimeout(%v, %v) = %v, want %v", tc.defaultTimeout, tc.desc, got, tc.want)
			}
		})
	}
}
