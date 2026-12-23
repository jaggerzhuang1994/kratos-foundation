#!/bin/sh
# 本地 kind 集群部署中间件与多角色业务应用。
# 用法：test/demo/run.sh up | down | reload（只重新构建并部署应用）| reject-config | restore-config。
set -eu
root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$root"
export PATH="$root/tools:$PATH"
cluster=foundation-demo
context=kind-$cluster
kubectl="kubectl --context $context"

ensure_tools() {
    command -v kind >/dev/null || GOBIN="$root/tools" go install sigs.k8s.io/kind@v0.33.0
}

# 宿主机代理若指向 127.0.0.1，节点容器内不可达；改写为 host.docker.internal 供镜像拉取使用。
node_proxy() {
    printf '%s' "${1:-}" | sed 's#127\.0\.0\.1#host.docker.internal#; s#localhost#host.docker.internal#'
}

create_cluster() {
    kind get clusters 2>/dev/null | grep -qx "$cluster" && return
    HTTP_PROXY=$(node_proxy "${HTTP_PROXY:-}") HTTPS_PROXY=$(node_proxy "${HTTPS_PROXY:-}") \
        NO_PROXY="${NO_PROXY:-localhost,127.0.0.1},.svc,.cluster.local" \
        kind create cluster --config test/demo/kind.yaml --wait 180s
}

build_app() {
    out=$(mktemp -d)
    CGO_ENABLED=0 GOOS=linux GOARCH=$(go env GOARCH) go build -tags demo -trimpath -o "$out/demo" ./test/demo/cmd/demo
    cp test/demo/Dockerfile "$out/Dockerfile"
    docker build -q -t foundation-demo:dev "$out" >/dev/null
    rm -rf "$out"
    kind load docker-image foundation-demo:dev --name "$cluster"
}

deploy_apps() {
    $kubectl apply -f test/demo/k8s/middleware.yaml
    $kubectl -n middleware rollout status deploy/mysql deploy/redis deploy/kafka --timeout=300s
    $kubectl -n middleware wait --for=condition=complete job/kafka-topics --timeout=300s
    $kubectl apply -f test/demo/k8s/apps.yaml
    apply_config test/demo/config.yaml
    $kubectl -n shop rollout restart deploy
}

apply_config() {
    $kubectl -n shop create configmap shop-config --from-file=config.yaml="$1" --dry-run=client -o yaml | $kubectl apply -f -
}

# reject-config 热下发一份非法客户端配置（重试次数超出 2–5），各应用拒绝更新并保留旧配置，
# 演示 client.config.rejected 日志和 log_events_total，restore-config 恢复。
reject_config() {
    broken=$(mktemp)
    awk '{ print } /^        enable: true$/ && !done { print "        max_attempts: 9"; done = 1 }' test/demo/config.yaml > "$broken"
    apply_config "$broken"
    rm -f "$broken"
    echo "已下发非法配置；ConfigMap 同步到 Pod 约需 1 分钟，之后查看 client.config.rejected 日志。恢复：$0 restore-config"
}

case "${1:-}" in
    up)
        ensure_tools; create_cluster; build_app; deploy_apps
        echo "查看指标可执行 $kubectl -n shop port-forward service/gateway 9001:9001"
        ;;
    reload) build_app; deploy_apps ;;
    reject-config) reject_config ;;
    restore-config) apply_config test/demo/config.yaml ;;
    down) kind delete cluster --name "$cluster" ;;
    *) echo "usage: $0 up|reload|down|reject-config|restore-config" >&2; exit 2 ;;
esac
