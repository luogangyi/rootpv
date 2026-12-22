# RootPV 部署指南

## 架构与前提

当前协议键统一使用 openfuyao.cn；已有安装升级前先阅读 [域名迁移指南](domain-migration.md)。

RootPV 默认在原生 containerd overlayfs snapshotter 上把容器可写层持久化到 PVC。
CRI-O + runc 后端改用 containers/storage overlay，安装值、备份、存储保护与卸载步骤见
[CRI-O 指南](cri-o.md)。下文安装命令及直接 YAML 默认面向 containerd，不能仅替换 socket 用于 CRI-O。
runc-v2 handler 使用 rootfs-runtime-wrapper 的 OCI CLI 路径；Kata + QEMU 使用
containerd-shim-rootpv-kata-v2 的 task API 代理路径。两者共用 admission、自动发现
catalog、rootfsd 和 PVC 单写者租约。RootPV 不安装 containerd、CRI-O、Kata、QEMU、驱动或 guest kernel，也不切换 kubelet endpoint。

安装前确认目标节点的原 runtime 可运行普通 Pod，PVC 使用适合 OverlayFS upper/work 的
Filesystem + ReadWriteOnce 存储，并验证实际文件系统支持所需 OverlayFS 选项。

运行状态位于 /run/rootpv/rootfs，节点 registry 与 wrapper 配置位于 /etc/rootpv。
业务 Pod 的 PVC anchor 为 .rootpv-anchor/<pod>/<container>，Webhook 注入
ROOTPV_POD_NAME 和只读 subPathExpr mount。

## 构建和安装

Kata 功能需要包含新 proxy shim 的镜像。使用本分支源码构建并推送到节点可访问的仓库，
不要仅以 latest 标签推断镜像包含本分支改动：

```bash
make image IMAGE=<image-repository>:<image-tag>
make push IMAGE=<image-repository>:<image-tag>

kubectl label node <node-name> openfuyao.cn/persistent-rootfs=true --overwrite

helm upgrade --install rootpv charts/rootpv \
  --namespace rootpv-system \
  --create-namespace \
  --set image.repository=<image-repository> \
  --set image.tag=<image-tag> \
  --set-string 'config.storagePolicy.allowStorageClasses[0]=<storage-class>' \
  --wait --timeout 10m
```

installer 把 OCI wrapper 和 Kata proxy shim 安装到选定节点的 /usr/local/bin。
node-agent 读取 containerd 主配置及 imports，生成 Shadow handler、0600 registry 和
adapter 就绪标签；源 handler 与导入文件保持原状。配置变更后的 containerd 重载/重启由
nodeAgent.runtimeConfigurator.restartCommand 控制。

如果 kubelet 或 containerd 数据目录不同于默认值，通过 values 文件设置：

```yaml
nodeAgent:
  kubeletRoot: /custom/kubelet
  hostPaths:
    kubelet: /custom/kubelet
    containerdLib: /custom/containerd
  allowedOverlaySnapshotRoots:
  - /custom/containerd/io.containerd.snapshotter.v1.overlayfs/snapshots
```

kubeletRoot 必须是 kubelet 实际使用的宿主机路径；hostPaths.kubelet 与其匹配。
allowedOverlaySnapshotRoots 同样使用 shim 在宿主机看到的真实路径。
更多参数见 [Helm Chart 说明](../../charts/rootpv/README.md)。
Controller 启动时读取 `storagePolicy.yaml`，只对自动建盘执行授权检查。
管理员仍需验证实际文件系统和 OverlayFS 能力。

## GitOps 或直接应用渲染后的清单

需要 Kubernetes YAML 时，使用本分支 Chart 渲染当前安装资源。目标集群只需要 kubectl；
Helm 只在渲染阶段使用：

```bash
helm template rootpv charts/rootpv \
  --namespace rootpv-system --include-crds \
  --set image.repository=<image-repository> \
  --set image.tag=<image-tag> \
  --set-string 'config.storagePolicy.allowStorageClasses[0]=<storage-class>' \
  > rootpv-rendered.yaml

kubectl create namespace rootpv-system --dry-run=client -o yaml | kubectl apply -f -
kubectl label node <node-name> openfuyao.cn/persistent-rootfs=true --overwrite
kubectl apply -f rootpv-rendered.yaml
```

同一组资源由 Helm release 或 GitOps 管理其中一种方式持有。`deploy/manifests` 的直接安装入口
也使用自动发现/catalog，步骤见下一节；不要同时由两种安装方式管理同一实例。

离线 helm template 会生成新的 TLS Secret 和 webhook caBundle。再次渲染并应用更新证书时，
同时重新启动 Controller，使其加载匹配的证书：

```bash
kubectl -n rootpv-system rollout restart deployment/persistent-rootfs-controller
```

## 直接使用 deploy/manifests

无需 Helm 时，可以继续使用 `kubectl apply -f deploy/manifests` 的安装入口。
这些清单现在与 Chart 使用同一套 runtime 自动发现：安装通用 wrapper/proxy，发布 inventory，
生成 catalog、shadow RuntimeClass、containerd handler 和本地 registry。
不再运行只生成 runc/NVIDIA 的旧 `configure-containerd-rootpv.sh`，也不预建固定 RuntimeClass。
已配置好的 Ascend runc-v2 handler 按相同方式接入。

Controller 仅在安装命名空间创建 catalog ConfigMap，并读取/更新 `rootpv-runtime-adapters`；
node-agent 仅可读取该 ConfigMap。RuntimeClass 仍使用集群级权限。
node-agent 的 `/host` 挂载只读；containerd 配置、`/etc/rootpv` 和 wrapper 安装目录
通过单独的可写挂载更新。节点代理仍为 privileged，这项收紧不构成宿主机安全隔离。

准备当前代码构建的镜像；ARM64 节点需要 ARM64 或多架构镜像。复制清单到本地发布目录，
把所有 `rootpv:latest` 替换成已推送的镜像标签。核对 DaemonSet 的宿主路径、
`allowedOverlaySnapshotRoots` 和 `--containerd-restart-command`；默认重启命令要求宿主使用 systemd。
非 systemd 宿主必须先替换该参数，并验证实际加载了新 runtime handler，再部署业务 Pod。

先应用 namespace、RBAC、ConfigMap 和 Service，准备 TLS 后再启用 Webhook：

```bash
# /path/to/rootpv-manifests 为已经修改镜像与节点路径的清单副本。
ROOTPV_MANIFESTS=/path/to/rootpv-manifests
kubectl apply -f "$ROOTPV_MANIFESTS/00-namespace.yaml"
kubectl apply -f deploy/crds
kubectl apply -f "$ROOTPV_MANIFESTS/10-rbac.yaml" -f "$ROOTPV_MANIFESTS/20-config.yaml" \
  -f "$ROOTPV_MANIFESTS/40-service.yaml"

ROOTPV_TLS_DIR=$(mktemp -d)
chmod 700 "$ROOTPV_TLS_DIR"
openssl req -x509 -nodes -newkey rsa:2048 -days 3650 \
  -keyout "$ROOTPV_TLS_DIR/tls.key" -out "$ROOTPV_TLS_DIR/tls.crt" \
  -subj /CN=persistent-rootfs-webhook.rootpv-system.svc \
  -addext 'subjectAltName=DNS:persistent-rootfs-webhook.rootpv-system.svc,DNS:persistent-rootfs-webhook.rootpv-system.svc.cluster.local'
kubectl -n rootpv-system create secret tls persistent-rootfs-webhook-tls \
  --cert="$ROOTPV_TLS_DIR/tls.crt" --key="$ROOTPV_TLS_DIR/tls.key" --dry-run=client -o yaml | kubectl apply -f -
ROOTPV_CA=$(base64 < "$ROOTPV_TLS_DIR/tls.crt" | tr -d '\n')
sed "s|caBundle: Cg==|caBundle: $ROOTPV_CA|" "$ROOTPV_MANIFESTS/60-webhook.yaml" \
  > "$ROOTPV_TLS_DIR/webhook.yaml"
cp "$ROOTPV_TLS_DIR/webhook.yaml" "$ROOTPV_MANIFESTS/60-webhook.yaml"
rm -rf "$ROOTPV_TLS_DIR"

kubectl label node <node-name> openfuyao.cn/persistent-rootfs=true --overwrite
kubectl apply -f "$ROOTPV_MANIFESTS/50-controller-deployment.yaml" -f "$ROOTPV_MANIFESTS/50-daemonset.yaml"
kubectl -n rootpv-system rollout status deploy/persistent-rootfs-controller --timeout=180s
kubectl -n rootpv-system rollout status ds/persistent-rootfsd --timeout=180s
kubectl apply -f "$ROOTPV_MANIFESTS/60-webhook.yaml"
```

后续使用这份已配置镜像和 CA 的副本执行 `kubectl apply -f "$ROOTPV_MANIFESTS"`。
不要重新应用仓库中的占位 CA；更换证书时同步更新 Secret、caBundle 并重启 Controller。
此处和 `scripts/install-webhook-certs.sh` 新生成的证书有效期为 3650 天（约 10 年），
与 Helm Chart 的默认值一致。已有证书的到期时间不会因升级脚本而改变，需重新签发并按上述步骤更新。
当前未提供自动续期，仍需在证书到期前完成轮换。
Ascend 的源 handler、源 RuntimeClass、驱动/runtime/plugin 仍须预先安装，见 [Ascend 指南](ascend.md)。
业务 Pod 显式使用 `runtimeClassName: ascend`；资源名本身不会触发 Ascend 路由。

**已有旧静态实例迁移**：先停止使用该实例的 RootPV 工作负载，保留 PVC，并备份节点配置。
旧 `persistent-rootfs-*` RuntimeClass 的 handler 与新生成值不同，Kubernetes 不允许原地修改 handler；
在确认没有 Pod 引用后，按名称删除本实例原先静态创建的 RuntimeClass，再启动新 Controller 重建。
从发布目录移除旧 `30-runtimeclasses.yaml`，不要再次应用它，也不要删除原厂 `ascend`/`nvidia` 等源 RuntimeClass。
迁移后按下节检查 catalog 与 adapter 就绪，再重建业务 Pod；旧的厂商能力标签不能代替新 adapter 就绪标签。

## 检查就绪

```bash
kubectl -n rootpv-system rollout status deploy/persistent-rootfs-controller --timeout=180s
kubectl -n rootpv-system rollout status ds/persistent-rootfsd --timeout=180s
kubectl get runtimeclass -l openfuyao.cn/managed-by=rootpv
kubectl get nodes -l openfuyao.cn/persistent-rootfs-ready=true
kubectl -n rootpv-system get configmap rootpv-runtime-adapters -o yaml
```

对于 Kata，还需出现 persistent-rootfs-kata-qemu，且目标节点带有
openfuyao.cn/rootpv-adapter-kata-qemu-v2 标签。Pod 能力标签与具体 adapter 就绪标签均需确认。
若 inventory 报告 runtime_digest_unavailable，检查 Kata ConfigPath 的可读性和 node-agent 日志；
摘要生成失败的 handler 不会被标记 resolved，reconcile 阶段的摘要错误会阻止此次配置和 registry 写入。

## 按 StorageClass 自动创建 PVC

默认关闭。先以关闭状态升级全部 Controller、Webhook 和节点。检查以下条件后再授权业务命名空间。

- 默认调度器必须遵守 `spec.schedulingGates`。在 Kubernetes 1.29 确认 `PodSchedulingReadiness` 已启用。
  使用 `runtimeClassMode: inject`、`flat-lowerdirs` 和就绪的 RootPV RuntimeClass。
- 两个 Pod Webhook 的选择器须覆盖目标 Pod，`failurePolicy` 为 `Fail`。保留 PVC 校验 Webhook 的集群范围及标签选择器。
  执行 `kubectl get pvc -A -l openfuyao.cn/rootfs-auto-pvc`，确认历史标签来源。来源不明时先排查，避免复用外部数据。
- 按租户隔离命名空间。能够提交 Pod 的用户可以间接申请存储，并可能通过同名 Pod 读到历史数据。
  使用 ResourceQuota 限制 PVC 数量和总容量，限制 `pods/binding` 和 `pods/ephemeralcontainers` 写权限。
- 存储类须支持 Filesystem、ReadWriteOnce 和 OverlayFS 的 upper/work。动态 CSI 需要已有的 provisioner，
  local 静态存储需要管理员预备匹配的 PV。RootPV 不创建 PV 或 StorageClass。

### 管理员配置

为已存在的 `demo` 命名空间启用时，把以下配置合并到当前 Helm values，保留原镜像、节点选择和运行时配置。

```yaml
config:
  storagePolicy:
    allowStorageClasses: [fast-ssd]
    denyStorageClasses: [nfs, cephfs]
    autoPVC:
      enabled: true
      namespaces: [demo]
      defaultSize: 10Gi
```

黑名单优先，只允许精确匹配的合法非空类名。首次申请使用 `defaultSize`，修改默认值不会调整已保留的盘。
Helm 通过 `checksum/config` 滚动 Controller。启用 `rbac.create` 时会在每个授权命名空间创建 RoleBinding。
使用静态清单时，将 `storagePolicy` 下的内容写入 `20-config.yaml` 的 `data.storagePolicy.yaml`，
按 `10-rbac.yaml` 末尾示例逐个授权，再更新 ConfigMap 并执行以下命令。使用外部 RBAC 时也要单独授权。

```bash
kubectl -n demo create rolebinding persistent-rootfs-auto-pvc \
  --clusterrole=persistent-rootfs-auto-pvc \
  --serviceaccount=rootpv-system:persistent-rootfs-controller \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n rootpv-system rollout restart deploy/persistent-rootfs-controller
kubectl -n rootpv-system rollout status deploy/persistent-rootfs-controller
```

自定义安装时替换安装命名空间和 ServiceAccount。存储策略文件缺失、无效或 Controller 身份缺失时，
自动请求会被拒绝。检查 Controller 日志和 `POD_NAMESPACE`、`POD_SERVICE_ACCOUNT` 的 Downward API 配置。

### 提交和验证

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: order-api
  namespace: demo
  annotations:
    openfuyao.cn/rootfs-storage-class: fast-ssd
spec:
  containers:
  - name: api
    image: busybox:1.36.1
    command: [sh, -c, "while true; do sleep 60; done"]
```

使用固定名称或 StatefulSet 的稳定序号。只有 `generateName` 的请求、自定义调度器和预填 `nodeName` 的请求会被拒绝。
默认选择所有普通容器。单选使用 `openfuyao.cn/rootfs-container: api`，多选使用
`openfuyao.cn/rootfs.spec: '[{"containerName":"api"},{"containerName":"worker"}]'`。两者互斥。
每个 Pod 只申请一个 PVC，每个目标独占 `containers/<容器名>/{upper,work,meta}`。
保持镜像链一致。更多组合见[兼容矩阵](../design/08-storageclass-auto-pvc-design.md#13-注解兼容性与优先级矩阵)。

```bash
kubectl -n demo describe pod order-api
kubectl -n demo get pvc -l openfuyao.cn/rootfs-auto-pvc=v1
kubectl -n demo exec order-api -- sh -c 'echo order-42 >/order-id.txt; sync'
```

| 现象 | 检查和处理 |
| --- | --- |
| `SchedulingGated` | 查看 `StorageClassNotFound`、`AutoPVCCreateFailed`、`AutoPVCConflict`。检查类名、配额、RoleBinding 和同名 PVC 的归属。修复后自动重试 |
| 调度门已移除，PVC 仍 Pending | 对于 `WaitForFirstConsumer`，调度后才能供卷。检查拓扑、PV 库存和 CSI 事件 |
| `AutoPVCBindingMismatch` | 停止重建，核对 Pod 的 `rootfs-pvc-uid`、PVC UID 和 PV `claimRef`。不要强制解锁或清空数据 |

### 数据保留与回滚

删除 Pod 或缩容后 PVC 仍占用配额并可能计费。原命名空间同名重建后执行
`kubectl -n demo exec order-api -- cat /order-id.txt` 可验证复用。PVC 的 `openfuyao.cn/rootfs-identity`
记录原命名空间和 Pod 名，`openfuyao.cn/rootfs-created-for-uid` 只用于区分首次建盘和复用事件。
确认无使用方、挂载与活动租约，完成备份后再由管理员删除闲置 PVC。删除影响盘内所有容器，
下次同名创建会申请空盘，底层数据按 PV 回收策略处置。

回滚前暂停新的自动申请，先处理仍带 `openfuyao.cn/rootfs-pvc-ready` 的 Pod。
在重建模板里移除存储类注解，显式开启 RootPV，声明 `rootpv-auto` 卷并引用原 `claimName`。
沿用原容器名和 `containers/<容器名>` 路径。多目标使用[完整条目](../design/08-storageclass-auto-pvc-design.md#32-变更准入)。
确认重建后可读原数据，再关闭自动建盘、降级组件并撤销新增的授权和 PVC 校验规则。

## 启用持久 rootfs

已有名为 rootpv-data 的 PVC 时，提交：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: rootpv-demo
  annotations:
    openfuyao.cn/persistent-rootfs: "true"
    openfuyao.cn/rootfs-container: app
    openfuyao.cn/rootfs-volume: data
    openfuyao.cn/rootfs-path: containers/app
    openfuyao.cn/rootfs-base-image-policy: Strict
spec:
  containers:
  - name: app
    image: <your-image>
    command: ["/bin/sh", "-ec", "echo ready; sleep 3600"]
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: rootpv-data
```

Webhook 向目标容器注入只读 PVC anchor，并选择 Shadow RuntimeClass。用户提交的 YAML
可只声明 volumes；不要手工删除最终 Pod 中的 anchor，也不要把持久写层的 backing PVC
整体挂到 /data 供应用直接修改 upper/work/meta。

选择设备 runtime 时使用其原 RuntimeClass，例如 nvidia；选择 Kata + QEMU 时增加
spec.runtimeClassName: kata-qemu。Kata 由原 RuntimeClass 保留节点选择和资源开销，
非目标 sidecar 使用普通根文件系统。

完整 Kata 测试清单与重建检查见 [Kata 使用指南](kata-qemu.md)，支持边界见
[兼容性方案](../design/04-compatibility-validation-plan.md)。

## 故障恢复：准入阻断与 `.recovery-incomplete` 标记

rootfsd 在恢复时若检测到运行态（`state.json`）损坏或版本/字段不合法，或无法确认
持久写层所有权，会进入 fail-closed：阻断该节点上**所有**持久写层的新租约创建，并尝试
落盘标记文件 `<RuntimeRoot>/.recovery-incomplete`（默认 `/run/rootpv/rootfs/.recovery-incomplete`）。
已被阻断时，日志会打印类似 `rootfsd: new leases blocked by ...` 的信息。

阻断为节点级（`LeaseManager` 为节点单例），影响该节点上新持久化容器的创建，已运行容器不受影响。
恢复须人工确认后删除标记，**删除前必须确认相关写层确实无人使用**：

1. 停止引用该持久写层的业务 Pod，确认没有进行中的写入或创建。
2. 定位并修复/移除损坏的运行态条目（`<RuntimeRoot>/<containerID>/state.json`），必要时核对对应 PVC。
3. 在对应节点以 root 删除标记，然后等待下一次 reconcile（默认每 30 秒）或重启 rootfsd：

```bash
rm -f /run/rootpv/rootfs/.recovery-incomplete
```

若标记落盘失败（如磁盘满 ENOSPC），rootfsd 会保留内存中的阻断证据并在下一轮重试写入，
期间继续阻断新租约；处理磁盘问题后可先重建标记、再按上述流程人工确认后删除。
在未确认写层无人使用前删除标记，可能导致多写者并发写同一 upper，造成数据损坏。

### PVC 清理失败和重新挂载

单个容器的恢复清理失败时，rootfsd 保留运行态，在下一轮协调重试。恢复删除会跳过
已失效的日志路径，保留委托 runtime 的根目录参数，并通过 rootfsd 日志报告命令失败。

正常释放需要将 `released` 写回 PVC。若旧挂载路径已消失，或恢复清理后写回租约遇到
只读错误（`EROFS`），继续持有 `lease.lock` 可能阻止 kubelet 卸载旧卷。此时 rootfsd
在清理挂载和委托 runtime 后再次确认旧任务已不存在，在 RootPV 安装命名空间创建带有
`rootpv.openfuyao.cn/lease-cleanup=v1` 标签的 Kubernetes Lease 记录，成功后才关闭
仍持有的锁文件并移除旧运行态。无法确认任务已退出、无法写入记录或租约写入遇到
`ENOSPC` 时，rootfsd 会保留运行态和仍持有的锁，在后续协调中重试。

PVC 重新挂载后，rootfsd 取得写层独占锁，核对清理记录与盘上的旧租约 ID、容器 ID 和
节点名，继续执行镜像一致性等检查。新租约落盘后，rootfsd 在后台核对并删除匹配的旧记录。
已释放和初始化中断的租约也会触发此检查。删除遇到临时错误时会有限次重试，队列满或
重试耗尽会记录日志。队列仅保存在内存中，进程退出可能留下旧记录，旧记录不能用于新租约。

节点 `/metrics` 中的 `persistent_rootfs_recovery_pending` 为 1 表示上轮协调仍有恢复任务
需要重试，协调成功后恢复为 0。若连续多轮为 1，可在节点日志中查找
`rootfs lifecycle cleanup will retry`，按容器 ID 排查挂载和权限错误。单卷重试期间
`/healthz` 仍返回成功。此指标不统计已完成租约替换后的后台记录删除。

使用自定义 RBAC 的部署须为节点服务账号在安装命名空间授予
`coordination.k8s.io/leases` 的 `create`、`get`、`delete` 权限。

### 初始化中断后的租约回收

没有清理记录时，初始化中断的回收由下一次对同一 `rootPath` 的 `Acquire` 触发。
`Reconcile` 不主动扫描孤立的 `lease.json`。仅当旧租约处于 `acquired`、记录了本节点
创建者的 PID 和启动时间、确认该进程已退出，且旧容器的 `state.json` 和 PVC 上的
`meta/mount-intent` 均不存在时，才允许重新申请。首次状态写入留下的空目录或
`state.json.tmp` 不再永久阻塞重试，新旧容器 ID 无需相同。同一 rootfsd 仍持有旧锁与
rootfsd 重启后的检查条件一致。
同进程回收若无法将旧租约写为 `released`，保留旧锁并返回错误。

wrapper/Kata shim 在申请租约时记录创建者身份，并在任何写层 Probe/Mount 前同步写入
`meta/mount-intent`；标记写入失败则中止创建。创建者仍存活时不会回收其租约，因此
初始化窗口内的重叠创建也受到单写者保护。挂载意图位于 PVC，不随运行态目录删除而消失：
即使恢复标记因 ENOSPC 未落盘、rootfsd 重启且旧运行态目录整个丢失，仍拒绝覆盖写层。
正常释放后的下一次申请会清除上一轮挂载意图。

已有状态文件（包括损坏文件）、挂载意图、检查错误、非 `acquired` 的未释放阶段，
以及升级前未记录创建者身份或来自其他节点的租约，均保持拒绝自动回收。遇到这些情况，
需要先确认写层无人使用，再按恢复流程处理；不能仅删除运行态目录来解除保护。
升级时应一并更新 rootfsd 与 wrapper/Kata shim，旧客户端仍可申请租约，但缺少身份的
孤立租约不会自动回收。

## 卸载与节点配置清理

先删除所有 RootPV workload，确认 runtime state、merged 挂载和 PVC 租约已释放，
再执行：

```bash
helm uninstall rootpv -n rootpv-system
kubectl delete namespace rootpv-system --ignore-not-found
```

Helm uninstall 当前不会自动恢复 containerd 配置或删除生成的节点 handler、别名和
RootPV Shadow RuntimeClass。需要按安装前备份完成节点配置恢复、验证 containerd 配置
实际生效，并在确认无存量 task 后移除本次安装的 RootPV 文件。保留原 runc/Kata handler、
原 RuntimeClass 和原 Kata/QEMU 安装；共享安装不能直接照搬临时测试实例的全量清理步骤。

## gVisor 接入

自动发现支持 io.containerd.runsc.v1。源 options 必须包含 TypeUrl 和绝对 ConfigPath，
shim TOML 中提供绝对 binary_name。生成的私有配置保留平台等选项，并设置 overlay2=none；
原生 shim 的全局启动配置还需 grouping=true，仅在 handler ConfigPath 设置不足以控制 shim 分组。
原生 gVisor handler 不变。原 RuntimeClass 为 gvisor 时，提交相同 RootPV 注解并使用
runtimeClassName: gvisor。要求 flat-lowerdirs，详见 [gVisor 指南](gvisor.md)。
真实 Webhook/catalog 与节点自动 reconcile 的限定验证见 [在线记录](../../tests/e2e/results/gvisor-online-2026-10-20.md)。

自动配置需要设置 `--containerd-restart-command`（Helm 已提供）；命令为空时，node-agent
会记录一次错误并停用 adapter 自动配置，不修改 handler、registry 或 adapter 就绪标签。

仅做手工隔离测试时，node-agent 可同时设置 --runtime-adapter-discovery=false 与
--publish-node-capabilities=false，避免自动改写 handler、registry 或节点标签；
这不构成正常自动发现安装路径，需要测试者预先准备路由和准入结果。默认仍启用 capability 发布。

## NVIDIA GPU 接入

先安装匹配的驱动、NVIDIA Container Toolkit 和 device plugin，验证普通 GPU Pod 能完成计算。
沿用原 `runtimeClassName: nvidia` 或已配置的模式专用 RuntimeClass，申请 GPU 资源并添加 RootPV 注解；
containerd 原生 CDI 也可使用节点默认 adapter。RootPV 保留设备分配与注入，不安装驱动或修改 MIG 切分。
接入步骤、CDI/legacy 区别、自定义节点路径和驱动升级边界见 [NVIDIA 指南](nvidia.md)，
整卡实测结果见 [验证记录](../../tests/e2e/results/nvidia-2026-11-08.md)。

## Ascend 接入

先验证原厂 runtime/device plugin 下的普通 NPU 计算，再用当前 Chart 或 `deploy/manifests` 自动发现 `ascend` runc-v2 handler。
ARM64 节点使用匹配架构的 RootPV 镜像；业务保留源 RuntimeClass 并添加 RootPV 注解。
containerd v3 配置、plugin 自身 RuntimeClass、芯片分配单位和版本边界见 [Ascend 指南](ascend.md)，
可复用 [完整 local PV 清单](../../tests/e2e/manifests/ascend.yaml)。
RootPV 不额外限定驱动/runtime 的数字版本；910C 已验证驱动 25.5.6、runtime/plugin 7.3.0、
CANN 8.5.0 A3 与 containerd 2.1.1。该组合不是最低版本要求，其他组合和升级路径须单独验收。
安装器执行成功不代表 handler 配置正确：核对生效配置为 `io.containerd.runc.v2`，并确认 plugin
实际通过 Ascend runtime 分配设备，详情见 [版本要求](ascend.md#版本与未覆盖范围)。

950DT 继续使用相同 runc-v2 接入方式；准备 26.1.0 plugin 的 UMDK、实际 socket 路径和资源键，
见 [950 接入说明](ascend.md#950dt-接入与当前验证状态)与 [诊断 YAML](../../tests/e2e/manifests/ascend-950.yaml)。
本环境按厂商方案配置 `udma` 并重启后完成实际计算与 RootPV 生命周期验证，见 [950 记录](../../tests/e2e/results/ascend-950-2026-11-12.md)；该参数配置不由 RootPV 自动修改。
