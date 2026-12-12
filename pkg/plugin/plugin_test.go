package plugin_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/transport"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/gatewaypb"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/testdata/routefixture"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/app"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/bootstrap"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/job"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/plugin"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/server"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/tracing"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	testpb "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/protobuf/proto"
)

type manifest struct {
	Methods   []string
	Services  []string
	Audiences map[string]string
	Scopes    map[string]string
}

// 模拟第三方插件从自己的生成协议读取 options，清单格式由插件定义。
func installRoutes(host plugin.Host) error {
	result := manifest{Audiences: make(map[string]string), Scopes: make(map[string]string)}
	for _, svc := range host.GRPCServices() {
		name := string(svc.FullName())
		result.Services = append(result.Services, name)
		if proto.HasExtension(svc.Options(), gatewaypb.E_Audience) {
			result.Audiences[name] = proto.GetExtension(svc.Options(), gatewaypb.E_Audience).(string)
		}
	}
	for _, endpoint := range host.Endpoints() {
		if endpoint.GRPCMethod != nil {
			result.Methods = append(result.Methods, string(endpoint.GRPCMethod.FullName()))
		}
		if md := endpoint.HTTPBinding; md != nil && proto.HasExtension(md.Options(), gatewaypb.E_RequiredScope) {
			result.Scopes[endpoint.Path] = proto.GetExtension(md.Options(), gatewaypb.E_RequiredScope).(string)
			result.Audiences[string(md.Parent().FullName())] = proto.GetExtension(md.Parent().Options(), gatewaypb.E_Audience).(string)
		}
	}
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	host.HandleManagement(http.MethodGet, "/management/routes", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	return nil
}

func TestPluginPublishesOnlyMountedMethodsOnManagementListener(t *testing.T) {
	servers := server.NewSpec()
	spec := bootstrap.NewSpec(app.NewSpec(), servers, job.NewSpec(), bootstrap.ConfigSources{})
	// Boot 先声明插件，再注册业务 RPC，插件仍应观测到最终路由。
	spec.Use(func(host plugin.Host) error {
		// 修改第一个插件拿到的切片不能影响 installRoutes。
		host.GRPCServices()[0] = nil
		return nil
	}, installRoutes).GRPC().Register(func(srv server.GRPCServer) error {
		testpb.RegisterTestServiceServer(srv, testpb.UnimplementedTestServiceServer{})
		routefixture.RegisterSchemaServer(srv, routefixture.UnimplementedSchemaServer{})
		return nil
	})
	spec.HTTP().Register(server.HandleMethod("/routefixture.Catalog/List", func(context.Context, *server.HTTPRequest) (any, error) { return nil, nil }))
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
	rt, cleanup, err := server.NewRuntime(config, logger, meter, tracer, servers)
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
	defer client.CloseIdleConnections()
	resp, err := client.Get(addr.String() + "/management/routes")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	var got manifest
	var want []string
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	// 同包还链接了 ReconnectService 等客户端描述符；快照中只允许这个已注册服务的 unary / stream 方法。
	for _, method := range testpb.TestService_ServiceDesc.Methods {
		want = append(want, testpb.TestService_ServiceDesc.ServiceName+"."+method.MethodName)
	}
	for _, stream := range testpb.TestService_ServiceDesc.Streams {
		want = append(want, testpb.TestService_ServiceDesc.ServiceName+"."+stream.StreamName)
	}
	slices.Sort(want)
	if !slices.Equal(got.Methods, want) || !slices.Equal(got.Services, []string{"grpc.testing.TestService", "routefixture.Schema"}) {
		t.Fatalf("published services %v, methods %v, want only the registered services with methods %v", got.Services, got.Methods, want)
	}
	if !maps.Equal(got.Scopes, map[string]string{"/api/catalog": "catalog.read", "/api/items": "catalog.read"}) ||
		!maps.Equal(got.Audiences, map[string]string{"routefixture.Catalog": "shop", "routefixture.Schema": "ops"}) {
		t.Fatalf("published custom options: scopes=%v audiences=%v", got.Scopes, got.Audiences)
	}
}
