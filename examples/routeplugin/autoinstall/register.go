// Package autoinstall 在业务入口空导入时为进程中的 Foundation 服务器启用示例插件。
package autoinstall

import (
	"github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/plugin"
)

func init() {
	if err := plugin.Register("example.gateway.routes", routeplugin.Install); err != nil {
		panic(err)
	}
}
