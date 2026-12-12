package server

import (
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/plugin"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/servicename"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Use 追加当前 Spec 的插件。每次 NewRuntime 按声明顺序安装，空参数没有影响。
func (s *Spec) Use(installers ...plugin.Installer) *Spec {
	s.plugins = append(s.plugins, installers...)
	return s
}

type pluginHost struct {
	endpoints  []plugin.Endpoint
	services   []protoreflect.ServiceDescriptor
	management ManagementBuilder
}

func (h *pluginHost) Endpoints() []plugin.Endpoint { return slices.Clone(h.endpoints) }

func (h *pluginHost) GRPCServices() []protoreflect.ServiceDescriptor { return slices.Clone(h.services) }

func (h *pluginHost) HandleManagement(method, path string, handler http.Handler) {
	h.management.Handle(method, path, handler)
}

// installPlugins 在单次组装内收集贡献。失败时整个 Runtime 回滚，重试时从原始 Spec 重新开始。
func (s *Spec) installPlugins(installers []plugin.Installer, endpoints []registeredEndpoint, prefix string, index httpRouteIndex, grpcServices map[string]grpcServiceInfo) ([]managementRoute, error) {
	sortEndpoints(endpoints)
	snapshot := pluginEndpoints(endpoints, prefix, index, grpcServices)
	var services []protoreflect.ServiceDescriptor
	for _, name := range slices.Sorted(maps.Keys(grpcServices)) {
		services = append(services, grpcServices[name].descriptor)
	}
	routes := slices.Clone(s.management.routes)
	for i, install := range installers {
		if install == nil {
			return nil, fmt.Errorf("server plugin %d is nil", i+1)
		}
		host := &pluginHost{endpoints: snapshot, services: services}
		if err := install(host); err != nil {
			return nil, fmt.Errorf("install server plugin %d: %w", i+1, err)
		}
		routes = append(routes, host.management.routes...)
	}
	return routes, nil
}

func pluginEndpoints(endpoints []registeredEndpoint, prefix string, index httpRouteIndex, grpcServices map[string]grpcServiceInfo) []plugin.Endpoint {
	snapshot := make([]plugin.Endpoint, 0, len(endpoints))
	for _, e := range endpoints {
		endpoint := plugin.Endpoint{Transport: e.transport, Method: e.method, Path: e.path, ServiceName: e.serviceName}
		switch e.transport {
		case "grpc":
			if servicename.IsFramework(protoreflect.FullName(e.service)) {
				continue
			}
			if service := grpcServices[e.service].descriptor; service != nil {
				endpoint.GRPCMethod = service.Methods().ByName(protoreflect.Name(e.method))
			}
		case "http":
			route := httpRoute{e.method, stripPathPrefix(e.path, prefix)}
			endpoint.HTTPBinding = index[route].method
		}
		snapshot = append(snapshot, endpoint)
	}
	return snapshot
}
