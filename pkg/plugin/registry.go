package plugin

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Register 供插件的 autoinstall 包在 init 中登记无状态安装函数。名称在进程内唯一。
// 非法声明、重名或首次获取快照后再登记都会返回错误。
func Register(name string, install Installer) error {
	return defaults.register(name, install)
}

// Registered 返回按名称排序的独立安装列表。首次调用冻结进程级声明。
// Foundation 在组装每个服务器时取一次快照，每个函数都接收当次的 Host。
func Registered() []Installer { return defaults.snapshot() }

var defaults registry

type registry struct {
	mu      sync.Mutex
	entries map[string]Installer
	frozen  bool
}

func (r *registry) register(name string, install Installer) error {
	if name == "" || strings.TrimSpace(name) != name || install == nil {
		return fmt.Errorf("invalid server plugin %q", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen {
		return fmt.Errorf("register server plugin %q: registry is frozen", name)
	}
	if _, exists := r.entries[name]; exists {
		return fmt.Errorf("server plugin %q already registered", name)
	}
	if r.entries == nil {
		r.entries = make(map[string]Installer)
	}
	r.entries[name] = func(host Host) error {
		if err := install(host); err != nil {
			return fmt.Errorf("server plugin %q: %w", name, err)
		}
		return nil
	}
	return nil
}

func (r *registry) snapshot() []Installer {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = true
	var installs []Installer
	for _, name := range slices.Sorted(maps.Keys(r.entries)) {
		installs = append(installs, r.entries[name])
	}
	return installs
}
