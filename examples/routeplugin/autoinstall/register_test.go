package autoinstall_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/transport"
	_ "github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/autoinstall"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/testdata/routefixture"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/server"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/tracing"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/protobuf/proto"
)

// 同一二进制组装两份应用，各自发布自己的清单，业务只登记要提供的服务。
func TestBlankImportPublishesInstanceRoutes(t *testing.T) {
	spec := server.NewSpec()
	spec.HTTP().Register(server.HandleMethod("/routefixture.Catalog/List", func(context.Context, *server.HTTPRequest) (any, error) { return nil, nil }))
	spec.GRPC().Register(func(srv server.GRPCServer) error {
		routefixture.RegisterCatalogServer(srv, routefixture.UnimplementedCatalogServer{})
		routefixture.RegisterSchemaServer(srv, routefixture.UnimplementedSchemaServer{})
		return nil
	})
	got := readManifest(t, spec)
	want := []manifestRoute{
		{"http", "GET", "/api/catalog", "routefixture.Catalog.List", "catalog.read"},
		{"http", "GET", "/api/items", "routefixture.Catalog.List", "catalog.read"},
		{"grpc", "List", "/routefixture.Catalog/List", "routefixture.Catalog.List", "catalog.read"},
	}
	if !slices.Equal(got.Routes, want) || !maps.Equal(got.Audiences, map[string]string{"routefixture.Catalog": "shop", "routefixture.Schema": "ops"}) {
		t.Fatalf("unexpected manifest: %+v", got)
	}
	empty := readManifest(t, server.NewSpec())
	if empty.Routes == nil || len(empty.Routes) != 0 || len(empty.Audiences) != 0 {
		t.Fatalf("unregistered service in second app: %+v", empty)
	}
}

type manifestRoute struct{ Transport, Method, Path, RPC, Scope string }
type manifest struct {
	Routes    []manifestRoute
	Audiences map[string]string
}

func readManifest(t *testing.T, spec *server.Spec) manifest {
	t.Helper()
	config := testconfig.New(t, "server", &config_pb.Server{Http: &config_pb.HttpServerOption{
		PathPrefix: proto.String("/api"),
		Health:     &config_pb.HttpServerOption_Health{Disable: proto.Bool(true)},
		Metrics:    &config_pb.HttpServerOption_Metrics{Disable: proto.Bool(true), Addr: proto.String("127.0.0.1:0")},
	}})
	logger, releaseLog, err := testlog.New(testlog.Config{TimeFormat: time.RFC3339, File: testlog.FileConfig{OutputConfig: testlog.OutputConfig{Disable: true}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseLog)
	info := appinfo.New("plugin-test")
	meter, releaseMeter, err := metrics.NewProvider(info)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseMeter)
	tracer, releaseTracer, err := tracing.NewProvider(config, info)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseTracer)
	rt, cleanup, err := server.NewRuntime(config, logger, meter, tracer, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	listeners := rt.ManagementServers()
	if len(listeners) != 1 {
		t.Fatalf("management listeners = %d", len(listeners))
	}
	srv := listeners[0]
	addr, err := srv.(transport.Endpointer).Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Start(context.Background()) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Stop(ctx); err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Error("management listener did not stop")
		}
	})
	client := &http.Client{Timeout: 3 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Get(addr.String() + "/management/routes")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	var got manifest
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	return got
}
