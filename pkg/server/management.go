package server

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
)

// ManagementBuilder 在组装阶段串行收集独立管理监听上的 HTTP 路由。
type ManagementBuilder struct {
	routes []managementRoute
}

type managementRoute struct {
	method, path string
	handler      http.Handler
}

// Management 返回管理路由构建器。监听地址取自 server.http.metrics.addr。
func (s *Spec) Management() *ManagementBuilder { return &s.management }

// Handle 声明一个精确匹配方法与绝对路径的管理端点。GET 也处理 HEAD，除非显式声明 HEAD。
// NewRuntime 在构造时检查声明和监听冲突。handler 由应用提供，不能为 nil，须支持并发请求。
func (b *ManagementBuilder) Handle(method, path string, handler http.Handler) *ManagementBuilder {
	b.routes = append(b.routes, managementRoute{method, path, handler})
	return b
}

// buildManagementHandler 编译路由快照，内置端点保留同一监听上的路径所有权。
func buildManagementHandler(routes []managementRoute, addr string, builtin []registeredEndpoint, next http.Handler) (http.Handler, []registeredEndpoint, error) {
	paths := make(map[string]map[string]http.Handler)
	var registered []registeredEndpoint
	for _, route := range routes {
		if _, err := http.NewRequest(route.method, "/", nil); err != nil || route.method == "" {
			return nil, nil, fmt.Errorf("invalid management method %q", route.method)
		}
		path := route.path
		uri, err := url.ParseRequestURI(path)
		if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
			uri.Path != path || strings.ContainsAny(path, " ?#") {
			return nil, nil, fmt.Errorf("invalid management path %q", path)
		}
		// 空指针和空函数装入 http.Handler 接口后，接口本身不再等于 nil。
		handler := reflect.ValueOf(route.handler)
		if !handler.IsValid() || (handler.Kind() == reflect.Pointer || handler.Kind() == reflect.Func) && handler.IsNil() {
			return nil, nil, fmt.Errorf("nil management handler for %s %s", route.method, path)
		}
		for _, endpoint := range builtin {
			if endpoint.listener == addr && (path == endpoint.path || (endpoint.service == "pprof" && strings.HasPrefix(path, pprofPrefix))) {
				return nil, nil, fmt.Errorf("management path %q conflicts with %s on %s", path, endpoint.service, addr)
			}
		}
		if paths[path] == nil {
			paths[path] = make(map[string]http.Handler)
		}
		if _, exists := paths[path][route.method]; exists {
			return nil, nil, fmt.Errorf("duplicate management route %s %s", route.method, path)
		}
		paths[path][route.method] = route.handler
		registered = append(registered, registeredEndpoint{transport: "http", service: "management", method: route.method, path: path, listener: addr})
	}
	for _, methods := range paths {
		if methods[http.MethodHead] == nil && methods[http.MethodGet] != nil {
			methods[http.MethodHead] = methods[http.MethodGet]
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods := paths[r.URL.Path]
		if methods == nil {
			next.ServeHTTP(w, r)
			return
		}
		if handler := methods[r.Method]; handler != nil {
			handler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Allow", strings.Join(slices.Sorted(maps.Keys(methods)), ", "))
		w.WriteHeader(http.StatusMethodNotAllowed)
	}), registered, nil
}
