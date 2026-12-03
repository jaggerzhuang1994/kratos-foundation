package gatewaypb_test

import (
	"testing"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/gatewaypb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
)

func TestServiceAndMethodOptionContracts(t *testing.T) {
	service := &descriptorpb.ServiceOptions{}
	proto.SetExtension(service, gatewaypb.E_Audience, "shop")
	method := &descriptorpb.MethodOptions{}
	proto.SetExtension(method, gatewaypb.E_RequiredScope, "catalog.read")
	if proto.GetExtension(service, gatewaypb.E_Audience) != "shop" || proto.GetExtension(method, gatewaypb.E_RequiredScope) != "catalog.read" {
		t.Fatal("option values did not round trip")
	}
}
