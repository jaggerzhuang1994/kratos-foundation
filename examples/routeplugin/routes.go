// Package routeplugin 演示第三方插件如何从业务 proto 读取自定义 option 并发布管理路由。
package routeplugin

import (
	"encoding/json"
	"net/http"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/gatewaypb"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/plugin"
	"google.golang.org/protobuf/proto"
)

type route struct {
	Transport string `json:"transport"`
	Method    string `json:"method"`
	Path      string `json:"path"`
	RPC       string `json:"rpc"`
	Scope     string `json:"scope"`
}

// Install 在服务器组装时读取已挂载的端点，并将本实例的只读清单交给管理 handler。
func Install(host plugin.Host) error {
	manifest := struct {
		Audiences map[string]string `json:"audiences"`
		Routes    []route           `json:"routes"`
	}{Audiences: make(map[string]string), Routes: []route{}}
	for _, svc := range host.GRPCServices() {
		if proto.HasExtension(svc.Options(), gatewaypb.E_Audience) {
			manifest.Audiences[string(svc.FullName())] = proto.GetExtension(svc.Options(), gatewaypb.E_Audience).(string)
		}
	}
	for _, ep := range host.Endpoints() {
		md := ep.GRPCMethod
		if ep.Transport == "http" {
			md = ep.HTTPBinding
		}
		if md == nil || !proto.HasExtension(md.Options(), gatewaypb.E_RequiredScope) {
			continue
		}
		scope := proto.GetExtension(md.Options(), gatewaypb.E_RequiredScope).(string)
		manifest.Routes = append(manifest.Routes, route{ep.Transport, ep.Method, ep.Path, string(md.FullName()), scope})
		svc := md.Parent()
		if proto.HasExtension(svc.Options(), gatewaypb.E_Audience) {
			manifest.Audiences[string(svc.FullName())] = proto.GetExtension(svc.Options(), gatewaypb.E_Audience).(string)
		}
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	host.HandleManagement(http.MethodGet, "/management/routes", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	return nil
}
