package controlgrpc

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/wanglongan587/cloud/internal/core"
)

// The optional process instance metadata is the only part of the lease holder a caller declares
// besides its ControllerId, so malformed values are rejected before any lease call is served.
func TestHolderValidatesControllerProcessInstance(t *testing.T) {
	const controller = "local-controller"
	cases := []struct {
		name      string
		instances []string
		want      string
		wantCode  codes.Code
	}{
		{name: "absent uses the empty instance", instances: nil, want: ""},
		{name: "one process instance", instances: []string{"6f1c0a3e-6d0b-4c25-9f0e-2b8a7a4f5f11"}, want: "6f1c0a3e-6d0b-4c25-9f0e-2b8a7a4f5f11"},
		{name: "longest accepted instance", instances: []string{strings.Repeat("a", maxInstance)}, want: strings.Repeat("a", maxInstance)},
		{name: "two values rejected", instances: []string{"process-a", "process-b"}, wantCode: codes.InvalidArgument},
		{name: "longer than the limit rejected", instances: []string{strings.Repeat("a", maxInstance+1)}, wantCode: codes.InvalidArgument},
		{name: "leading whitespace rejected", instances: []string{" process-a"}, wantCode: codes.InvalidArgument},
		{name: "trailing whitespace rejected", instances: []string{"process-a "}, wantCode: codes.InvalidArgument},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			md := metadata.Pairs(HolderMetadata, controller)
			for _, instance := range c.instances {
				md.Append(InstanceMetadata, instance)
			}
			ctx, err := holder(metadata.NewIncomingContext(context.Background(), md))
			if c.wantCode != codes.OK {
				if status.Code(err) != c.wantCode {
					t.Fatalf("holder error = %v, want code %s", err, c.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("holder: %v", err)
			}
			claims, ok := ctx.Value(claimsKey{}).(*core.Claims)
			if !ok || claims.Instance != c.want || claims.Subject != controller || claims.Role != "controller" || claims.Kind != "service" {
				t.Fatalf("claims = %+v", claims)
			}
		})
	}
}
