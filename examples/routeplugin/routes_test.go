package routeplugin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/testdata/routefixture"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/plugin"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type testHost struct {
	plugin.Host
	endpoints []plugin.Endpoint
	handler   http.Handler
}

func (h *testHost) Endpoints() []plugin.Endpoint                       { return h.endpoints }
func (h *testHost) GRPCServices() []protoreflect.ServiceDescriptor     { return nil }
func (h *testHost) HandleManagement(_, _ string, handler http.Handler) { h.handler = handler }

func TestInstallReadsRegisteredGRPCMethodOptions(t *testing.T) {
	md := routefixture.File_routefixture_contract_proto.Services().ByName("Catalog").Methods().ByName("List")
	host := &testHost{endpoints: []plugin.Endpoint{
		{Transport: "grpc", Method: "List", Path: "/routefixture.Catalog/List", GRPCMethod: md},
		{Transport: "http", Method: "GET", Path: "/manual"},
	}}
	if err := Install(host); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	host.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/management/routes", nil))
	var got struct{ Routes []route }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := route{"grpc", "List", "/routefixture.Catalog/List", "routefixture.Catalog.List", "catalog.read"}
	if len(got.Routes) != 1 || got.Routes[0] != want {
		t.Fatalf("routes = %+v", got.Routes)
	}
}
