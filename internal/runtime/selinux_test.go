package runtime

import (
	"errors"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
)

func TestValidateEnforcingMountPolicies(t *testing.T) {
	tests := []struct {
		name      string
		mounts    []VolumeMount
		enforcing bool
		wantErr   bool
	}{
		{name: "legacy mode is allowed when SELinux is not enforcing", mounts: []VolumeMount{{Source: "/srv/data"}}, wantErr: false},
		{name: "private mode", mounts: []VolumeMount{{Source: "/srv/data", SELinux: SELinuxPrivate}}, enforcing: true},
		{name: "shared mode", mounts: []VolumeMount{{Source: "/srv/data", SELinux: SELinuxShared}}, enforcing: true},
		{name: "omitted mode is blocked on enforcing host", mounts: []VolumeMount{{Source: "/srv/data"}}, enforcing: true, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateEnforcingMountPolicies(test.mounts, test.enforcing)
			if (err != nil) != test.wantErr {
				t.Fatalf("error=%v, wantErr=%t", err, test.wantErr)
			}
			if test.wantErr && !strings.Contains(err.Error(), "existing source was not relabeled") {
				t.Fatalf("error does not describe the non-mutating behavior: %v", err)
			}
		})
	}
}

func TestValidateMountLabelClaims(t *testing.T) {
	tests := []struct {
		name     string
		wanted   []mountLabelClaim
		existing []mountLabelClaim
		wantErr  bool
		wantKind error
	}{
		{
			name:   "disjoint private sources",
			wanted: []mountLabelClaim{{containerID: "new", source: "/srv/a", mode: SELinuxPrivate}},
			existing: []mountLabelClaim{
				{containerID: "old", source: "/srv/b", mode: SELinuxPrivate},
			},
		},
		{
			name:   "shared source may be reused",
			wanted: []mountLabelClaim{{containerID: "new", source: "/srv/data", mode: SELinuxShared}},
			existing: []mountLabelClaim{
				{containerID: "old", source: "/srv/data", mode: SELinuxShared},
			},
		},
		{
			name:   "shared source can adopt a legacy mount",
			wanted: []mountLabelClaim{{containerID: "new", source: "/srv/data", mode: SELinuxShared}},
			existing: []mountLabelClaim{
				{containerID: "old", source: "/srv/data"},
			},
		},
		{
			name:   "private source may not be reused",
			wanted: []mountLabelClaim{{containerID: "new", source: "/srv/data", mode: SELinuxPrivate}},
			existing: []mountLabelClaim{
				{containerID: "old", source: "/srv/data", mode: SELinuxPrivate},
			},
			wantErr:  true,
			wantKind: errdefs.ErrAlreadyExists,
		},
		{
			name:   "omitted and private modes conflict",
			wanted: []mountLabelClaim{{containerID: "new", source: "/srv/data", mode: SELinuxPrivate}},
			existing: []mountLabelClaim{
				{containerID: "old", source: "/srv/data"},
			},
			wantErr:  true,
			wantKind: errdefs.ErrAlreadyExists,
		},
		{
			name: "overlapping sources in one container cannot use different modes",
			wanted: []mountLabelClaim{
				{containerID: "new", source: "/srv/data", mode: SELinuxShared},
				{containerID: "new", source: "/srv/data/db", mode: SELinuxPrivate},
			},
			wantErr: true,
		},
		{
			name:   "nested sources cannot mix shared and private",
			wanted: []mountLabelClaim{{containerID: "new", source: "/srv/data/db", mode: SELinuxPrivate}},
			existing: []mountLabelClaim{
				{containerID: "old", source: "/srv/data", mode: SELinuxShared},
			},
			wantErr:  true,
			wantKind: errdefs.ErrAlreadyExists,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateMountLabelClaims(test.wanted, test.existing)
			if (err != nil) != test.wantErr {
				t.Fatalf("error=%v, wantErr=%t", err, test.wantErr)
			}
			if test.wantKind != nil && !errors.Is(err, test.wantKind) {
				t.Fatalf("error=%v, want kind %v", err, test.wantKind)
			}
		})
	}
}
