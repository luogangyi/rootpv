# 按 StorageClass 自动创建 RootPV 根盘 PVC

本分支已实现，默认关闭。基于 2026-12-22 同步的 `master`（`c52fe59`）。

## 1. 用户如何使用

在管理员已启用自动创建的命名空间里，Pod 只需增加 `openfuyao.cn/rootfs-storage-class`。
**RootPV 为每个 Pod 创建或复用一个 PVC，每个选中的容器独占盘内的 `containers/<容器名>/` 目录。**
只写存储类时默认选择全部普通容器，也可以用注解指定一个或多个目标。

### 1.1 单容器 Pod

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
    - name: app
      image: busybox:1.36.1
      command: ["sh", "-c", "while true; do sleep 3600; done"]
```

首次创建时，RootPV 为 `demo/order-api` 申请一个 PVC。`app` 容器在根目录新建的
`/order-id.txt` 保存在该 PVC 的 `containers/app/upper/order-id.txt`。删除 Pod 后 PVC 保留。用同一份 YAML 重建时，
只要原 PVC 仍在、镜像链通过 `Strict` 检查，就能在原路径读到该文件。生产环境建议固定镜像 digest。

**根目录的持久化范围**与[现有手动模式](../../README_ZH.md)相同。镜像层提供只读内容，
RootPV 把容器 `/` 的 OverlayFS 可写层放在 PVC 上，保留镜像自带的程序和配置。
每个目标容器只注入一个只读的定位挂载（anchor），不能将 PVC 直接挂到 `/` 覆盖镜像。
其他卷的挂载点、未选中的 sidecar 和进程内存不在持久化范围内。

### 1.2 多容器 Pod 的根目录如何分配

下面的 `order-service` 有三个普通容器。要让 `api` 和 `worker` 持久化各自的 `/`，
同时保留 `metrics` 的临时可写层，只需在 `rootfs.spec` 中列出前两个容器名。

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: order-service
  namespace: demo
  annotations:
    openfuyao.cn/rootfs-storage-class: fast-ssd
    openfuyao.cn/rootfs.spec: >-
      [{"containerName":"api"},{"containerName":"worker"}]
spec:
  containers:
    - name: api
      image: busybox:1.36.1
      command: ["sh", "-c", "while true; do sleep 3600; done"]
    - name: worker
      image: busybox:1.36.1
      command: ["sh", "-c", "while true; do sleep 3600; done"]
    - name: metrics
      image: busybox:1.36.1
      command: ["sh", "-c", "while true; do sleep 3600; done"]
```

以下三种配置使用同一个 PVC。表中目录均相对于 PVC 根目录，注解名省略 `openfuyao.cn/` 前缀。

| 在 `rootfs-storage-class: fast-ssd` 之外的选择 | `api` 的根盘目录 | `worker` 的根盘目录 | `metrics` 的根盘目录 |
| --- | --- | --- | --- |
| 不加其他注解 | `containers/api/` | `containers/worker/` | `containers/metrics/` |
| 只加 `rootfs-container: api` | `containers/api/` | 不持久化 | 不持久化 |
| 只加上例的 `rootfs.spec` | `containers/api/` | `containers/worker/` | 不持久化 |

三个容器看到的根目录都是 `/`。按上例配置，`api` 和 `worker` 可以分别新建 `/order-id.txt` 并写入不同内容。
PVC `rootpv-4811aec114f89a10b8a848c058179b4f` 上的对应路径如下。

| 容器 | 新建文件在 PVC 中的位置 | OverlayFS 工作目录 | RootPV 元数据目录 | 只读 anchor 来源 |
| --- | --- | --- | --- | --- |
| `api` | `containers/api/upper/order-id.txt` | `containers/api/work/` | `containers/api/meta/` | `.rootpv-anchor/order-service/api/` |
| `worker` | `containers/worker/upper/order-id.txt` | `containers/worker/work/` | `containers/worker/meta/` | `.rootpv-anchor/order-service/worker/` |
| `metrics` | 不写入根盘 PVC | 无 | 无 | 无 |

每个目标容器将自身镜像的只读层与独立的 `upper` 合并为 `/`，并独立使用 `work`、`meta` 和单写租约。
只读 anchor 用于定位卷，应用不需要访问这些内部目录。管理员配置的 `10Gi` 是整个 Pod 的根盘申请量，所有目标容器共享空间。
一个容器写满盘会影响其他目标容器。需要独立容量、不同存储类或自定义路径时可沿用手动 PVC 模式。

**选择范围。** 默认选择 RootPV 首次变更准入时 `spec.containers` 中的全部容器，包括已在列表里的
sidecar。`initContainers`（含可重启的 init 容器）和 `ephemeralContainers` 均不参与。
首次选定后，其他 Webhook 再追加的容器不自动加入。需要稳定排除 sidecar 时，应显式列出目标。

### 1.3 注解兼容性与优先级矩阵

以下矩阵只描述**用户提交的原始 Pod 或 Pod 模板注解**，名称均省略 `openfuyao.cn/` 前缀。
未设置 `rootfs-storage-class` 时保留现有行为，普通 Pod、手动 PVC 和已有
[OpenKruise Agents](../user-guide/openkruise-agents.md) 的 `volumeClaimTemplates` 不变。
设置该键即请求自动创建。该值必须是非空且合法的 Kubernetes StorageClass 名称（DNS-1123 subdomain，不隐式裁剪首尾空白），为空、格式非法或未获授权时拒绝，不推断默认 StorageClass。

| 与 `rootfs-storage-class` 一起提交的注解 | 兼容性 | 未填写时 | 显式填写时的优先级或冲突处理 |
| --- | --- | --- | --- |
| `persistent-rootfs` | 有条件 | 存储类注解已启用 RootPV | `"true"` 与自动启用等价。`"false"`、`"wrapper"` 或其他值均拒绝，禁止静默关停 |
| `rootfs-container` | 兼容单选 | 未设置 `rootfs.spec` 时默认全选 | 单个容器名优先于默认全选。空值、名称不存在、逗号列表或与 `rootfs.spec` 同时出现均拒绝 |
| `rootfs.spec` | 兼容显式列表 | 按 `rootfs-container` 或默认全选 | 列表取代默认目标集合。与任何简单配置注解同时出现时拒绝，条目规则见下表 |
| `rootfs-volume` | 互斥 | Webhook 生成 `rootpv-auto` | 手动卷引用与自动分配冲突，即使同名也拒绝 |
| `rootfs-path` | 互斥 | 逐容器生成 `containers/<容器名>` | 不允许用一个路径覆盖自动目录，即使只有一个目标也拒绝 |
| `rootfs-base-image-policy` | 有条件 | 每个目标均为 `Strict` | 无 `rootfs.spec` 时仅接受 `Strict`，作用于全部选中目标。与 `rootfs.spec` 混用、`Reset` 或 `Rebase` 均拒绝 |
| `rootfs-quota` | 互斥 | 管理员的 `defaultSize` 决定首次申请量 | 目录配额不能覆盖 PVC 容量，出现即拒绝 |
| 未知的 `rootfs-*`、`persistent-rootfs*` 或 `runtime-adapter-*` 注解 | 拒绝 | 无影响 | 变更准入直接返回完整键名，例如 `openfuyao.cn/rootfs-size` |
| 其他业务注解 | 兼容 | 无影响 | 原样保留，不参与 RootPV 配置计算 |

**优先级从高到低为管理员策略、合法的显式选择、默认全选。**
`rootfs-container` 与 `rootfs.spec` 具有相同优先级，二者互斥，即使指定了同一个容器也拒绝。
Webhook 按键是否存在检查冲突，拒绝时指出冲突字段。调整 YAML 顺序、把值留空都不会改变规则，
无效的显式选择也不会回退到全选。

`rootfs.spec` 必须是非空 JSON 数组。解析时使用仅包含白名单字段的独立输入结构，启用未知字段拒绝（`DisallowUnknownFields`）并校验无尾部多余内容，防止 `"volumeName": ""` 等空值或拼写错误被静默忽略。与它互斥的简单配置为 `rootfs-container`、`rootfs-volume`、
`rootfs-path`、`rootfs-base-image-policy` 和 `rootfs-quota`。`persistent-rootfs: "true"` 可与列表共存。

| `rootfs.spec[]` 字段 | 自动模式是否允许用户填写 | 有效值与处理 |
| --- | --- | --- |
| `containerName` | 必填 | 按普通容器名精确匹配。缺失、空值、同名重复或找不到容器时拒绝整个请求 |
| `mode` | 可选 | 仅接受 `overlay-upper`，省略时自动补齐 |
| `baseImagePolicy` | 可选 | 仅接受 `Strict`，省略时自动补齐 |
| `volumeName`、`path` | 否 | 卷名由 Webhook 统一生成，目录由容器名生成，禁止指定其他卷或共用写层 |
| `quota` 或其他字段 | 否 | 拒绝并指出字段，防止无效配置被忽略 |

以下是系统写入的保留字段，不属于用户可覆盖的配置。用户在原始 CREATE 请求中禁止预填这些字段；Webhook 重入时仅接受完整的已规范化对象并按第 3.2 节全量复验。

| 保留注解 | 写入方 | 用户提交规则 |
| --- | --- | --- |
| `persistent-rootfs-wrapper`、`persistent-rootfs-mutated`、`persistent-rootfs-config-hash` | 变更 Webhook | 原始请求禁止预填或覆盖 |
| `original-runtime-class`、`effective-runtime-class`、`runtime-adapter-id`、`runtime-adapter-mode`、`runtime-adapter-config-hash` | 变更 Webhook | 原始请求禁止预填或覆盖。用户通过 `spec.runtimeClassName` 选择原始运行时 |
| `rootfs-pvc-uid` | Controller | CREATE 时必须缺失，放行时写入一次，后续不可更改 |

### 1.4 哪些重建可以找回原盘

下表描述重新创建 Pod 时的行为。已创建的 Pod 不能通过修改注解增减持久化目标或切换存储类。

| 操作 | 根盘行为 |
| --- | --- |
| 容器重启、同命名空间同名 Pod 重建、StatefulSet 同序号副本重建 | 复用同一 PVC。同名目标通过各自的 `Strict` 检查后恢复原目录，Pod UID 可以改变 |
| StatefulSet 扩容、缩容后再扩容 | 各序号独立，缩容保留 PVC，序号恢复后复用 |
| 调换容器顺序或增减目标 | PVC 名不变，按容器名定位。取消选择后原目录保留，重新选中同名目标时复用 |
| 容器改名 | 仍用同一 PVC，按新名称定位目录。新名称从未使用过时创建空写层，旧目录不迁移、不清理 |
| 更改命名空间或 Pod 名 | 视为另一块根盘，原盘保留 |
| 只改 StorageClass | 原盘存在时报告冲突，禁止隐式换盘或迁移 |
| 只有 `generateName`，没有确定的 `metadata.name` | 首版拒绝自动模式并给出提示。Deployment、Job 等随机命名副本需要独立的稳定实例标识才能跨次复用 |

选择稳定名称是为了同时满足副本隔离和删 Pod 重建后恢复数据。
[StatefulSet 的副本身份](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#pod-identity)
包含固定序号。判断时检查实际的 `metadata.name`，允许同时带 `generateName`。
对只有前缀的请求，[变更准入](https://github.com/kubernetes/kubernetes/blob/v1.34.3/staging/src/k8s.io/apiserver/pkg/endpoints/handlers/create.go)
可能早于[服务端生成最终名称](https://github.com/kubernetes/kubernetes/blob/v1.34.3/staging/src/k8s.io/apiserver/pkg/registry/generic/registry/store.go)。
按前缀共享会让并行副本争抢写层，按随机后缀分配又会在每次滚动更新时留下旧盘。
此类工作负载本身（如 Deployment、Job）在提交模板时仍会被 API Server 接受，但在其控制器创建带随机名的 Pod 时会被 RootPV 准入拒绝，并通过控制器的 `FailedCreate` 等事件暴露原因。
此类工作负载可由上层控制器分配独立 PVC，再走现有接口；类似 OpenKruise Agents 需要 PVC 随上层 CR 一并回收的场景也应继续使用 `volumeClaimTemplates`，因为自动模式的 PVC 不带 `ownerReferences`。

## 2. 创建与调度时序

推荐把请求转换和资源创建分开。**Webhook 在 Pod 创建时写入确定的卷引用，Controller 在 Pod 落库后创建或核验 PVC。**
在两步之间用 `spec.schedulingGates` 暂停调度，防止已有同名 PVC 在身份核验前被挂载。

```mermaid
sequenceDiagram
    participant A as API Server
    participant W as RootPV Webhook
    participant C as RootPV Controller
    participant S as 调度器与存储控制器
    participant N as kubelet 与 RootPV 节点组件
    A->>W: 创建 Pod，携带 StorageClass
    W-->>A: 卷引用、目标容器、anchor、RuntimeClass、调度门
    A->>A: 校验通过后保存 Pod
    A-->>C: 观察到带调度门的 Pod
    C->>A: 检查存储策略并查询 PVC
    opt PVC 不存在
        C->>A: 在 Pod 所在命名空间创建 PVC
    end
    C->>C: 校验 PVC 归属、规格与 UID
    C->>A: 一次 PATCH 记录 PVC UID 并移除自己的调度门
    A-->>S: 允许调度
    S->>S: 完成卷绑定与节点选择
    S-->>N: 已分配节点，卷可供挂载
    N->>N: 核验 PVC 与 PV，定位挂载，申请租约并组装根目录
```

**放行条件是 PVC 已存在且核验通过，允许它仍为 `Pending`。**
对于 `Immediate`，存储控制器可以在 PVC 创建后立即供应卷。
对于 [`WaitForFirstConsumer`](https://kubernetes.io/docs/concepts/storage/storage-classes/#volume-binding-mode)，
调度器需要结合 Pod 的拓扑限制选择节点。如果 RootPV 持有调度门等待 `Bound`，双方会互相等待。
RootPV 不设置 `selected-node`、不预绑 PV，也不替用户修改节点选择条件。

| 其他做法 | 未采用的原因 |
| --- | --- |
| 在变更 Webhook 中直接创建 PVC | [准入通过不保证对象最终落库](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#side-effects)，后续拒绝、重试和 dry-run 会使副作用难以管理 |
| 创建 Pod 后再补 `spec.volumes` | 卷声明必须在创建时确定，普通 Pod 更新不能追加 PVC 卷 |
| 仅依赖调度器等待缺失的 PVC | 已有同名 PVC 时不会等待，无法保证先核验归属 |
| 使用通用临时卷 | [通用临时卷的 PVC 随 Pod 回收](https://kubernetes.io/docs/concepts/storage/ephemeral-volumes/#generic-ephemeral-volumes)，不满足同名重建复用要求 |

## 3. 从用户请求到已有 RootPV 接口

### 3.1 根盘名称与 PVC 规格

用命名空间和 Pod 名组成稳定标识 `v1/<namespace>/<podName>`，对其 UTF-8 字节（无换行）求 SHA-256，
将摘要的前 16 字节编码为 32 个小写十六进制字符，加前缀 `rootpv-` 作为 PVC 名。名称长度固定，避免长 Pod 名截断后冲突。
完整标识保存在 PVC 上用于二次比较。容器名只用于选择盘内目录，目标列表变化不会改变 PVC 名。
Pod UID、镜像、StorageClass 和容量均不参与命名。
命名算法属于持久化协议，升级时必须能找到旧盘。

以第 1.1 节的 `demo/order-api` 为例，若管理员配置首次申请 `10Gi`，Controller 提交的 PVC 如下。

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: rootpv-fe85af77b468f69f2d8906bd5cb1947c
  namespace: demo
  labels:
    openfuyao.cn/rootfs-auto-pvc: "v1"
  annotations:
    openfuyao.cn/rootfs-identity: v1/demo/order-api
    openfuyao.cn/rootfs-initial-size: 10Gi
    openfuyao.cn/rootfs-created-for-uid: "f955af8d-766f-4c25-898b-aa8c31915343"
spec:
  storageClassName: fast-ssd
  accessModes: [ReadWriteOnce]
  volumeMode: Filesystem
  resources:
    requests:
      storage: 10Gi
```

- `openfuyao.cn/rootfs-created-for-uid` 记录首次申请该 PVC 的 Pod UID。放行成功后，若该值与当前 Pod UID 相同，Controller 发出 `AutoPVCCreated`。同名重建后 UID 不同，或旧 PVC 缺少该键时，发出 `AutoPVCReused`。
  这使创建超时重试或副本接手时的事件分类保持一致。该字段不参与命名、归属校验或复用决策，复用时保持原值。Pod 上的 `rootfs-pvc-uid` 则记录实际绑定目标的 **PVC UID**。
- PVC 与 Pod 同命名空间。省略 Pod `ownerReferences`，不随 Pod 删除。只创建普通 PVC，
  不设置 `selector`、`volumeName`、`dataSource` 或 `dataSourceRef`，不创建 PV 或 StorageClass。
- 动态 CSI 由现有 provisioner 供应卷。`kubernetes.io/no-provisioner` 的 local 存储类需要管理员预备匹配的 PV。
  只开放已经验证可承载 OverlayFS upper/work 的文件系统，StorageClass 名称本身不能证明文件系统能力。
- `ReadWriteOnce` [允许同节点的多个 Pod 访问](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#access-modes)。
  继续执行 RootPV 单写租约、镜像链校验与异常清理，任何路径都不能凭 Pod 名相同强占旧租约。

### 3.2 变更准入

当前 [`ParsePodSpec`](../../internal/rootfs/spec.go) 会先检查启用标记，再要求 `volumeName`
对应 Pod 已声明的 `persistentVolumeClaim` 卷。因此在 [`MutatePod`](../../internal/webhook/pod.go)
调用它**之前**，增加自动模式的规范化步骤。新注解保留在 Pod 上供控制器核验。

先按第 1.3 节校验用户输入，按容器名排序并生成下游已有的两种格式之一。
[现有解析器](../../internal/rootfs/spec.go) 禁止混用简单注解和 `rootfs.spec`，
[运行时目标选择](../../internal/runtimewrapper/spec.go) 又会优先读取 `rootfs-container`。
因此不能一边保留单容器注解，一边生成列表，否则其他目标可能被漏掉。

| 输入 | 写入 Pod 的根盘配置 |
| --- | --- |
| 只选中一个容器且未提交 `rootfs.spec` | 生成简单注解。第 1.1 节对应 `rootfs-container: app`、`rootfs-volume: rootpv-auto`、`rootfs-path: containers/app`、`rootfs-base-image-policy: Strict` |
| 选中多个容器，或用户提交了 `rootfs.spec` | 只写完整的 `rootfs.spec`。如果默认全选时传了顶层 `rootfs-base-image-policy: Strict`，将它展开到每个条目并移除顶层键 |

第 1.2 节的 `rootfs.spec` 经补齐后，注解中的 JSON 如下。两个条目使用同一个卷名，各有独立目录。

```json
[
  {"containerName":"api","volumeName":"rootpv-auto","path":"containers/api","mode":"overlay-upper","baseImagePolicy":"Strict"},
  {"containerName":"worker","volumeName":"rootpv-auto","path":"containers/worker","mode":"overlay-upper","baseImagePolicy":"Strict"}
]
```

| 公共字段 | 写入规则 |
| --- | --- |
| `openfuyao.cn/persistent-rootfs` | 先设为 `"true"`，再由现有路由逻辑写入 `wrapper` 和 `persistent-rootfs-wrapper: "true"` |
| `spec.volumes` | 每个 Pod 只追加一个 `rootpv-auto`，其 `persistentVolumeClaim.claimName` 为第 3.1 节的计算结果，卷源可写 |
| `spec.schedulingGates` | 每个 Pod 只追加一个 `openfuyao.cn/rootfs-pvc-ready`，保留其他调度门 |
| 目标容器的环境变量与挂载 | 每个目标分别注入 `ROOTPV_POD_NAME` 和只读 `/var/run/rootpv/rootfs-anchor/rootpv-auto`，`subPathExpr` 为 `.rootpv-anchor/$(ROOTPV_POD_NAME)/<容器名>`。未选容器不注入 |

之后沿用现有解析、RuntimeClass 选择、adapter 校验和 anchor 注入。
[`HandleMutatePod`](../../internal/admission/handler.go) 在自动模式下按以下规则生成增量补丁。

- **权威命名空间与名称**：CREATE 准入中 `req.Object.Raw` 的 `metadata.namespace` 可能为空（例如 `kubectl -n demo apply` 省略该字段）。`HandleMutatePod` 与 `HandleValidatePod` 必须以 `AdmissionRequest.Namespace` 为权威命名空间；若对象内 `metadata.namespace` 非空且与 `req.Namespace` 不一致则拒绝。同样若 `req.Name` 与 `pod.Name` 均非空且不一致则拒绝。
- **精准 JSON Patch**：自动模式补充 `spec.volumes`、`spec.schedulingGates` 补丁，以及对目标容器 `env`、`volumeMounts` 的按索引补丁（对缺失或为 `null` 的数组 `add` 整个数组，已有数组用 `/-` 追加，重入无变更时返回空补丁）。用原始请求 JSON 判断字段存在性，避免覆盖业务卷、其他门和更高版本 Kubernetes 的未知容器字段；移除顶层 `rootfs-base-image-policy` 时同步更新注解。
- **两态重入判定（保持 `sideEffects: None` 与 `reinvocationPolicy: IfNeeded`）**：Kubernetes `AdmissionRequest` 不提供“是否重入”标记，因此 Webhook 按严格两态处理，且不向 API Server 发起网络请求（`GET StorageClass` 留给 Controller）：
  - **原始请求态**：不存在任何系统保留注解（含 `persistent-rootfs: "wrapper"`）、`rootfs-volume`/`rootfs-path`、`rootpv-auto` 卷、anchor 挂载、目标容器同名 `ROOTPV_POD_NAME` 环境变量或 `openfuyao.cn/rootfs-pvc-ready` 调度门，按第 1.3 节校验并规范化输出。
  - **完整规范化重入态**：所有生成注解、确定的 `claimName`、可写 `rootpv-auto` 卷、逐目标精确 `ROOTPV_POD_NAME`（`fieldRef: metadata.name`）与只读 anchor 挂载、`openfuyao.cn/rootfs-pvc-ready` 调度门、路由证据及 `config-hash` 全部完整且通过重算校验（同时要求策略仍允许、`rootfs-pvc-uid` 缺失、原已选目标容器均仍在 `spec.containers` 中）。重入时沿用已选目标列表，不再次执行默认全选，不重复追加卷、门、环境变量或挂载。
  - 任何**部分预填或不一致状态**（例如只带零散内部注解、预填 `rootfs-pvc-uid`、仅预填 `persistent-rootfs: "wrapper"` 或部分保留卷/挂载）一律拒绝。
- **跨容器引用隔离**：检查范围覆盖全部 `spec.containers` 与 `spec.initContainers`。禁止保留卷名 `rootpv-auto` 冲突、禁止其他卷复用同一自动 PVC 的 `claimName`、禁止非目标容器或 `initContainers` 挂载 `rootpv-auto`、禁止目标容器重复挂载或占用 `/var/run/rootpv/rootfs-anchor/rootpv-auto`、禁止为 anchor 同时设置 `subPath` 或设为可写，冲突时拒绝并保留无关业务卷。
- **运行环境与调度约束**：自动模式要求 `runtimeClassMode=inject` 和有效的 RootPV runtime 路由。首版只接受默认调度器（同时接受空字符串 `""` 和 Kubernetes 默认补齐后的 `"default-scheduler"`，拒绝其他自定义调度器），拒绝在 CREATE 时预填 `spec.nodeName` 的请求。可通过 `nodeSelector` 或亲和性指定拓扑。

### 3.3 校验准入

[`HandleValidatePod`](../../internal/admission/handler.go) 根据 `operation`、`oldObject`、`namespace` 和 `userInfo` 区分 **CREATE** 与 **UPDATE**。Webhook 使用内存配置，不访问 API Server。

1. **CREATE 全量校验**：校验存储策略（`autoPVC.enabled`、授权命名空间、允许/禁止的 StorageClass）和实时 runtime 路由。要求恰有一个可写自动卷 `rootpv-auto`（`persistentVolumeClaim.readOnly` 为 `false`）、恰有一个 `openfuyao.cn/rootfs-pvc-ready` 调度门、无 `spec.nodeName`、默认调度器（`""` 或 `"default-scheduler"`）、且不存在 `openfuyao.cn/rootfs-pvc-uid`。
   按权威命名空间和 Pod 名复算 PVC 名，逐目标复算 `containers/<容器名>` 路径与 `config-hash`。校验全部 `spec.containers` 和 `spec.initContainers`：每个目标恰有一个正确的 `ROOTPV_POD_NAME` 与只读 anchor（`subPath` 为空），其他容器和卷不得引用 `rootpv-auto` 或同一 `claimName`。现有 `ContainerRootfsSpec.PVCName` 标为 `json:"-"`，
   `specHash` 也不包含 StorageClass，不能单凭摘要证明绑定正确。
2. **UPDATE 不可变性与状态跃迁校验**：同时比对 `oldObject` 与新对象，拒绝事后开启、移除或改写自动模式、目标、存储类、卷、路径、anchor 与路由证据（含 `persistent-rootfs*`、`rootfs-*`、`rootfs.spec`、`original/effective-runtime-class`、`runtime-adapter-*` 与 `spec.runtimeClassName`）。
   比较 `volumes`、普通容器和 init 容器的 `volumeMounts`、`volumeDevices` 和 `env` 时，省略字段、`null` 与空数组等价。非空数组仍需保持元素和顺序一致。
   仅允许两类合法更新：
   - **无关更新**：`openfuyao.cn/rootfs-pvc-ready` 门的存在状态与 `openfuyao.cn/rootfs-pvc-uid` 的值均未改变（例如业务标签/注解更新、finalizer 增删、其他控制器移除各自的调度门）。
   - **放行跃迁**：仅允许配置中的 Controller 完整 ServiceAccount 用户名（`system:serviceaccount:<installNamespace>:<controllerSA>`），在单次更新中将 `oldObject` 的 `openfuyao.cn/rootfs-pvc-ready` 门移除、同时首次写入非空 `openfuyao.cn/rootfs-pvc-uid`，且保持其他调度门和所有 RootPV 配置不变。后续该 UID 不可再更改或移除，也不允许重新加入该调度门。
3. **升级与策略解耦**：只要新旧对象任一包含自动请求、保留调度门或 PVC UID 标记，就必须进入上述校验，防止删掉单个注解绕过检查。
   普通 Pod 和手动模式不进入自动创建逻辑。
   **UPDATE 校验只检查新旧对象的不可变性与状态跃迁，不再重验实时 `storagePolicy` 或实时 `RuntimeCatalog` 摘要**，避免策略变更、Controller 滚动重启或 adapter 摘要更新阻塞运行中或带门 Pod 的无关更新与删除（如移除 finalizer）；新策略由 CREATE 准入与 Controller 放行前检查强制执行。
   （注：现有 `pods` 规则不拦截 `pods/ephemeralcontainers` 子资源，具备该子资源权限的调试账号与命名空间内特权运维处于同一信任边界，不建议向非受信任租户开放 `pods/ephemeralcontainers` 写权限。）

## 4. Controller 如何创建和复用 PVC

在 [`persistent-rootfs-controller`](../../cmd/persistent-rootfs-controller/main.go) 内新增独立的
`internal/autopvc` 调谐逻辑，复用 client-go，不依赖 runtime catalog 是否启用。
开启运行时发现时，先同步执行首轮目录调谐，再启动自动建盘。仅 CREATE 和变更准入重入按当前目录与 `MutationVersion` 校验路由。
对已准入的带门 Pod，Controller 在建盘前和放行前都检查当前存储授权、目标规格、卷和 anchor、`config-hash`、wrapper 标记及非空且与准入记录一致的 `runtimeClassName`。
保留准入时的路由证据，不再按实时目录重算 adapter 摘要或要求变更版本与当前二进制一致。即使等待期间目录更新或 Controller 升级，存储条件恢复后仍可放行。

当 `autoPVC.enabled` 为 `false` 或授权命名空间列表为空时，**不启动**自动创建的 informer 与工作队列，对未启用集群零额外 watch 和内存开销。
启用时仅对 `autoPVC.namespaces` 中的授权命名空间建立 Pod/PVC informer（并剥离无用字段如 `managedFields`）与限速工作队列。Pod 新增、更新及重连同步时只入队仍带门且未写入 PVC UID 的有效对象。正在删除、已成功或已失败的 Pod 不参与索引，Pod 删除事件不入队。
通过 Pod informer 的自定义索引按 `<namespace>/<expectedPVCName>` 索引带调度门的等待中 Pod，PVC 的 `Add`、`Update` 和 `Delete` 事件（例如冲突盘或 `Terminating` 盘删除完成）均唤醒相关请求。
队列键包含 `<namespace>/<podName>/<podUID>`，缓存只用于触发，关键判断使用 API Server 最新对象；对可恢复失败设置**有界指数退避上限**（如上限 `60s`），避免使用 client-go 默认 `1000s` 上限导致修复 StorageClass 或配额后长时间不收敛。

1. **确认请求仍有效。** 重新 GET Pod，检查 UID、删除时间、终态、调度门、`rootfs-pvc-uid` 尚未写入和规范化配置。
   Pod 已消失、换代、正在删除、已终止或已放行时停止。不能从 Pod 提供的任意 `claimName` 构造创建请求。
2. **检查策略。** 校验授权命名空间和存储类，GET StorageClass 确认存在且未删除。
   按 Pod 身份重算唯一的 PVC 名，核对所有目标引用的卷和目录。策略不符时保留调度门并记录事件。
3. **查询或创建。** GET 同名 PVC。仅 `NotFound` 进入创建分支，使用本次生效的默认容量生成第 3.1 节的对象。
   已存在、创建成功或 `AlreadyExists` 都重新 GET 后走同一校验。超时后先查再重试，禁止改用随机名。
4. **核验归属。** 要求受保护的版本标签（`v1`）、完整标识、命名空间和名称匹配，无外部 owner，
   无删除时间，状态仅允许为空、`Pending` 或 `Bound`（拒绝 `Lost` 及未知状态）。核对 StorageClass 与请求一致、卷模式为 `Filesystem`、
   访问模式仅有 `ReadWriteOnce`，且没有选择器或外部数据源。
   以 PVC 记录的初始容量为下限，用 `resource.Quantity.Cmp` 比较当前申请量，允许管理员已完成的扩容。
   拒绝接管、覆写、缩容、删除或绕过冲突盘。允许绑定控制器填写的 `spec.volumeName`；若 PVC 已为 `Bound`，进一步核对 `spec.volumeName` 非空且对应 PV 的 `spec.claimRef` 与该 PVC 的命名空间、名称和 UID 一致（复用 Controller 已有的 `persistentvolumes/get` 权限），避免把已知绑定错位的卷放行到节点。
5. **放行。** 再读 Pod 确认仍有效且未删除，用 JSON Patch 对 Pod UID、`resourceVersion` 和门所在下标的名称执行
   `test`，再一次性写入已核验的 PVC UID（JSON Pointer 转义为 `/metadata/annotations/openfuyao.cn~1rootfs-pvc-uid`）并仅删除 RootPV 的门。冲突后从第一步重试。
   仅在 Pod PATCH 成功后，通过 `core/v1` Events（匹配现有 RBAC）发出 `AutoPVCCreated` 或 `AutoPVCReused` 事件，避免双副本竞争时失败副本误报。
   PATCH 时若 Pod 已删除（`NotFound`），直接结束调谐。Controller 不等待 PV 绑定，不更新 Pod 状态，不负责调度。

默认部署有两个 Controller 副本。确定性 PVC 名、API 的创建唯一性及带前置条件的 Pod PATCH
使并发调谐可重入。若创建 PVC 后进程退出，另一个副本重新校验现有 PVC 即可放行。
跨资源操作没有原子事务，Pod 在创建 PVC 期间被删除可能留下未使用的盘，按保留策略处理。

## 5. 节点如何使用这块盘

[`PodRootfsFromPod`](../../internal/node/reconciler.go) 读取规范化后的简单注解或 `rootfs.spec`，通过普通 PVC 卷定位存储。
节点不需要理解 StorageClass 的供应参数，不负责创建卷。

1. 自动模式下，要求 RootPV 调度门已移除、Pod 有非空 `openfuyao.cn/rootfs-pvc-uid`，且每个目标引用的卷为 `rootpv-auto`、其 `claimName` 与按 `(namespace, podName)` 复算的确定性 PVC 名一致。
   扩展 [`pvcResolver`](../../internal/node/pvc_resolver.go)，在首次注册前核对 PVC 未在删除、受保护标签 `openfuyao.cn/rootfs-auto-pvc=v1`、身份注解 `openfuyao.cn/rootfs-identity`、PVC UID、`Bound`、非空 `spec.volumeName` 及 PV 的 `claimRef` 命名空间、名称和 UID。
   缺失、不符或查询失败时禁止注册和准备目录，通过去重限频的 `core/v1` Event 报告 `AutoPVCBindingMismatch`（节点 ServiceAccount 已有 `events` 写权限）并等待重试。
2. 自动模式的缓存键加入预期 PVC UID，周期同步只缓存已验证的绑定；同时在 `PodRootfs` 中记录自动模式的预期 `(PVCName, ExpectedPVCUID, ExpectedPVName)`。
   在 [`ResolveRootfs`](../../internal/rootfsd/manager.go) 获取新租约前通过节点注入的校验函数绕过缓存重新查询 PVC 与 PV 绑定（核对 PVC UID、未删除、`Bound`、`spec.volumeName == ExpectedPVName` 以及 PV `claimRef`）。
   绑定失效时立即淘汰对应缓存项并拒绝新租约，阻止新容器使用上次登记的目标，同时保留已运行容器按 `LeaseID`/`MetaDir` 执行的清理与释放路径。
   [`persistentRootfsRequested`](../../internal/rootfsd/manager.go) 同时识别 `openfuyao.cn/persistent-rootfs-wrapper == "true"` 与 `openfuyao.cn/rootfs-storage-class`，确保未注册或绑定失效时严格 fail-closed 并正确触发 wrapper 重试，不会误返回 `fallback`。
3. [`DiscoverPVCHostPath`](../../internal/rootfsd/manager.go) 按准确 PV 名定位 kubelet 的 CSI 或 local 挂载。
   目标卷尚未挂好时继续等待，禁止猜测其他候选卷。`PreparePod` 逐目标在 `containers/<容器名>/` 下准备
   `upper`、`work`、`meta`。自动模式（尤其是多容器场景）要求节点使用 `flat-lowerdirs` 模式（该模式下 `acquireResolvedLease` 仅锁定并操作当前目标目录，避免 legacy nested 分支清理同 Pod 其他容器的 `work` 目录）。
   运行时按 Pod UID 和容器名选定目标，按根盘目录校验镜像链、获取租约并挂载
   OverlayFS。一个容器重启或释放租约不能清理其他目标的目录、挂载或租约。
   不改变 OCI wrapper、Kata shim、磁盘布局和现有恢复协议。

## 6. 部署与权限

### 6.1 管理员配置

当前 [Chart](../../charts/rootpv/values.yaml) 和[直接部署清单](../../deploy/manifests/20-config.yaml)
会生成 `storagePolicy.yaml`，由 [Controller](../../cmd/persistent-rootfs-controller/main.go) 在启动时加载。以下是给 `demo` 开启功能的 Helm values 示例。

```yaml
config:
  storagePolicy:
    allowStorageClasses: [fast-ssd]
    denyStorageClasses: [nfs, cephfs]
    requirePVCVolume: true
    requireSubPathAnchor: true
    autoPVC:
      enabled: true
      namespaces: [demo]
      defaultSize: 10Gi
```

- 默认 `enabled: false`、命名空间列表为空。开启时只对明确列出的业务命名空间和非空白名单项生效，
  黑名单优先。解析 `storagePolicy.yaml` 时保留对现有 `requirePVCVolume`、`requireSubPathAnchor` 字段的兼容，但对自动模式严格忽略/拒绝既有默认配置中的空字符串 `""`、通配符（如 `*`）及非 DNS-1123 名称；`autoPVC.namespaces` 同样禁止空值、通配符和系统命名空间（`kube-system`、`kube-public`、`kube-node-lease` 及 RootPV 自身安装命名空间）。
  示例的 `10Gi` 是建议的首次申请默认值，可按集群磁盘规格和成本调整。
  容量必须是正的 Kubernetes Quantity。改变默认值只影响新盘，不重设已保留 PVC 的容量。
- Controller 新增 `--storage-policy-config` 参数（默认 `/etc/persistent-rootfs/storagePolicy.yaml`），在两条 runtime 配置加载路径上都读取该文件。
  Controller 启动时加载，配置变更通过滚动更新生效：Helm 的 [`controller-deployment.yaml`](../../charts/rootpv/templates/controller-deployment.yaml) 为 Pod 模板添加 `checksum/config` 注解以随 `helm upgrade` 自动滚动，静态清单修改 ConfigMap 后需执行 `kubectl rollout restart`。
  `storagePolicy.yaml` 当前仅用于自动模式授权与默认容量，不改变现有普通 Pod 和手动模式行为。禁用、文件缺失、YAML/策略无效或所选类不允许时，**保持 Webhook 服务存活并仅对自动模式 fail-closed**（避免单个配置笔误通过 `failurePolicy: Fail` 导致全集群普通 Pod 无法创建），绝不回退到 Go 代码中的默认存储类列表授权。
- [调度门](https://kubernetes.io/docs/concepts/scheduling-eviction/pod-scheduling-readiness/)在 Kubernetes 1.30 稳定。
  对项目已有的 [1.29 基线](https://github.com/kubernetes/kubernetes/blob/v1.29.0/pkg/features/kube_features.go#L1161)
  需验证 `PodSchedulingReadiness` 已启用且调度器遵守它。启用前检查 Webhook 的 `namespaceSelector` 与 `objectSelector` 覆盖范围、`failurePolicy: Fail`、
  调度门保留与移除、节点版本（含 `flat-lowerdirs` 模式）和实际存储能力。未覆盖的命名空间连新注解也不会被处理，不能向用户开放该入口。

### 6.2 权限与归属保护

| 组件 | 新增权限或约束 |
| --- | --- |
| Controller | 复用现有 Pod、PVC、PV 读权限和 `core/v1` Events 权限。增加集群级 `storage.k8s.io` `storageclasses/get`，定义一个不全局绑定的 `ClusterRole`（仅含 `persistentvolumeclaims/create` 和 `pods/patch`），在每个获准命名空间通过 `RoleBinding` 绑定到 Controller ServiceAccount |
| 节点 | 复用现有 PVC、PV 读权限与 `core/v1` Events 权限，不授予存储写权限 |
| 业务用户 | 只提交 Pod。允许自动模式意味着可以通过 Pod 间接申请存储，按租户隔离命名空间，用 [ResourceQuota](https://kubernetes.io/docs/concepts/policy/resource-quotas/#quota-for-storage) 限制 PVC 数量与总容量 |

Controller 不需要 PVC 的 `update`、`patch`、`delete` 或创建 PV 的权限。
Helm 在 `autoPVC.enabled && rbac.create` 时为 `autoPVC.namespaces` 中的每个命名空间渲染 `RoleBinding`（目标命名空间须预先存在）；静态清单 `10-rbac.yaml` 默认不创建业务命名空间 `RoleBinding`，提供按命名空间绑定的示例模板。
RBAC 无法把 `pods/patch` 限定到单一字段，需限制授权范围并在校验准入中约束放行操作。
Controller 通过 Deployment 注入的 Downward API（`POD_NAMESPACE` + `POD_SERVICE_ACCOUNT`）或启动参数确定自身完整身份 `system:serviceaccount:<installNamespace>:<controllerSA>`（避免硬编码 `rootpv-system` 或默认 SA 名；未配置时自动模式与 PVC 归属写入均 fail-closed）。
[同一命名空间的工作负载创建权限](https://kubernetes.io/docs/concepts/security/rbac-good-practices/#workload-creation)
通常已允许引用其中的卷。默认按该命名空间作为信任边界，**同名复用会继承旧数据**。
互不信任的租户需使用不同的命名空间。业务账号不应持有 `pods/binding` 等绕过调度的权限。

PVC 的名称和标签都可由用户构造。为使第 4 节的归属校验可信，在同一个服务增加 PVC 校验端点（`/validate-v1-pvc`）。

- 对 `persistentvolumeclaims` 的 CREATE、UPDATE 用 `objectSelector` 匹配存在
  `openfuyao.cn/rootfs-auto-pvc` 标签的对象。[选择器对新旧对象均生效](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#matching-requests-objectselector)，
  因此移除标签的更新也会被检查。保持 `sideEffects: None` 和 `failurePolicy: Fail`。
  **该 PVC Webhook 不应叠加业务缩窄的 Pod `namespaceSelector`**——由于 `objectSelector` 由 API Server 在发起调用前本地评估，集群内普通 PVC 不会被拦截、无额外延迟和故障面；同时可以阻止用户在尚未开启自动模式的命名空间预先伪造带保留标签的 PVC。
- 只允许安装时配置的 Controller 完整 ServiceAccount 创建带保留标签的 PVC，且 CREATE 时同步校验结构不变式（标签值 `"v1"`、`openfuyao.cn/rootfs-identity` 与确定性 PVC 名一致、`openfuyao.cn/rootfs-initial-size` 与 `spec.resources.requests.storage` 一致、`Filesystem`/`ReadWriteOnce`、无 `ownerReferences`/`selector`/`dataSource*`/`volumeName`）。
- UPDATE 时禁止向已有 PVC 补此标签，禁止移除或修改版本。`openfuyao.cn/rootfs-identity`、`openfuyao.cn/rootfs-initial-size` 和 `openfuyao.cn/rootfs-created-for-uid` 的键是否存在及其值均不可变。旧 PVC 若缺少 `rootfs-created-for-uid`，可继续复用，但不得补写该键，即使值为空串。
  **禁止向受管 PVC 追加或修改 `ownerReferences`**。省略该列表与空数组等价。允许原生绑定（含 `spec.volumeName` 首次写入与绑定注解）、保护 finalizer 和合法扩容更新。
  启用前先部署保护规则并清查已有同标签对象，来源不明时不开放该命名空间。
- 同步修改 [Helm 模板](../../charts/rootpv/templates/webhooks.yaml) 和[静态 Webhook](../../deploy/manifests/60-webhook.yaml)。
  [证书脚本](../../scripts/install-webhook-certs.sh) 逐项更新 Webhook CA。Helm 中 PVC 校验与 Pod 校验共用 `webhook.matchPolicy` 和 `webhook.timeoutSeconds`，PVC 校验始终使用 `failurePolicy: Fail`。
  [RBAC 模板](../../charts/rootpv/templates/rbac.yaml) 与[静态 RBAC](../../deploy/manifests/10-rbac.yaml) 保持一致。

## 7. 失败处理与数据回收

| 现象 | 可观察结果及处置 |
| --- | --- |
| 注解冲突、无稳定名称、策略禁止 | 准入拒绝并指出字段，不创建 Pod 或 PVC |
| 存储类不存在、配额不足、`LimitRange` 拒绝、无创建权限 | Pod 保持 `SchedulingGated`，发出 `StorageClassNotFound` 或 `AutoPVCCreateFailed`（附 API 原因）。修复后按有界退避自动重试 |
| 同名 PVC 不受管理、归属或规格不符、正在删除、`Lost` | 保持调度门，发出 `AutoPVCConflict`，保留现场，禁止改写现有卷 |
| Controller 重启、API 超时、并发创建 | 按队列退避重试。成功后发出 `AutoPVCCreated` 或 `AutoPVCReused`，记录 PVC 名与 UID |
| 已放行但 PVC 长期 `Pending` | 查看 Pod 调度事件、PVC 供应事件、可用拓扑和静态 PV 库存，不重复建卷 |
| 放行后 PVC 消失、同名换 UID 或绑定错位 | 当前 Pod 停止新的根盘准备，报告 `AutoPVCBindingMismatch`，不补空盘，不回退到临时根目录 |
| 旧租约仍有效、镜像链变化、文件系统不支持 OverlayFS | 按原有 RootPV 机制阻止启动，保留数据，禁止强制解锁或自动重置 |

Controller 对持续失败的请求限速并合并重复事件。管理员可用
`kubectl -n demo get pvc -l openfuyao.cn/rootfs-auto-pvc=v1` 盘点保留卷，
按 PVC 上的 `openfuyao.cn/rootfs-identity` 反查命名空间和原 Pod 名。缩容、删除 Pod、安装回滚都不触发 RootPV 删除 PVC，
闲置卷仍占配额且可能持续计费。

**显式删除 PVC 会影响该 Pod 下所有容器的持久化目录，包括已取消选择的容器。** 先停止使用方、确认无挂载和活动租约并完成必要备份，
再由管理员删除。底层数据的处置取决于 [PV 回收策略](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#reclaiming)。
首版不另建永久登记表。若 PVC 已被彻底删除，下一次同名 Pod 创建无法区分首次使用和误删，
会申请新空盘。需要恢复时应先暂停工作负载，恢复存储并通过手动 PVC 模式接入。

## 8. 实施顺序与验收

1. 在 `internal/rootfs` 实现确定性命名与自动模式解析，在 `internal/webhook`、`internal/admission`、
   `internal/httpapi` 增加规范化、JSON Patch、Pod 更新校验和 PVC 归属保护。
2. 在 `internal/config`、Controller 入口和 `internal/autopvc` 接入策略、调谐队列与事件。
   在 `internal/node` 和 `internal/rootfsd` 接入 UID 核验及失效处理，覆盖已登记目标的失效场景。
3. 同步 Chart、静态清单、安装脚本、两份 README 和部署指南。先以关闭状态升级所有副本和节点，
   确保没有旧 Webhook 忽略新注解，再为试点命名空间启用。
   回滚时按如下顺序操作，避免提前关闭控制器导致带门 Pod 滞留：先暂停新的自动模式申请，等待或清理所有仍带 `openfuyao.cn/rootfs-pvc-ready` 调度门的 Pod；再在重建模板中移除存储类注解，显式启用 RootPV，声明 `rootpv-auto` 卷并引用原 `claimName`（单目标填写简单注解，多目标使用第 3.2 节展开后的完整 `rootfs.spec`，各目标继续使用原来的 `containers/<容器名>`），确认重建后数据可读；最后关闭 `autoPVC` 配置、降级组件并撤销新增 RBAC 与 PVC Webhook。

以下为验收条件。已验证场景和限制见[自动建盘验证记录](../../tests/e2e/results/auto-pvc-2026-12-22.md)。

| 层次 | 必测场景与判定 |
| --- | --- |
| 单元测试 | 复算两例 PVC 名。不同 Pod 不串盘，同一 Pod 调换容器顺序、增减目标均不换盘。按第 1.3 节逐行验证默认值、显式选择、互斥冲突、未知字段与非法列表；覆盖 `storagePolicy.yaml` 空串/通配符/系统命名空间拦截 |
| 多容器 | 第 1.2 节三种选择分别生成 3、1、2 个目标，每次只有一个自动 PVC。`api` 和 `worker` 向 `/order-id.txt` 写不同内容，重建后分别读回。`metrics` 未选中时无 anchor 且看不到文件。验证新增 sidecar、单容器重启、旧目录复用及 `initContainers` 引用拦截 |
| 准入集成 | 把 JSON Patch 实际应用到原 Pod，再次调用结果不变（重入返回空补丁）。覆盖省略 `metadata.namespace`（使用 `req.Namespace`）与 `spec.schedulerName: default-scheduler`。已有业务卷与其他门保留。dry-run 和后续拒绝均零 PVC。伪造标签（含未开启命名空间）、给受管 PVC 追加 `ownerReferences`、篡改 UID、提前移门、部分预填保留字段均被拒绝；策略或 RuntimeCatalog 变化后，已有/带门 Pod 的无关更新与 finalizer 清理不被阻塞 |
| Controller | 等待期间运行时目录或变更版本变化不阻塞放行，存储授权被撤销时继续保留门。双副本并发、创建成功但响应丢失、PATCH 冲突、Pod 删除后同名换代只操作正确 UID。`autoPVC.enabled: false` 不启动 informer。外部 PVC 不被接管，已 `Bound` 但 PV `claimRef` 错位的 PVC 不被放行。冲突 PVC 删除、StorageClass 补建或配额/`LimitRange` 恢复后在有界退避内自行收敛 |
| 安装与回滚 | 两种部署方式的证书（含 PVC Webhook CA）、跨命名空间 `RoleBinding`、自定义 SA/命名空间身份、Helm `checksum/config` 滚动更新、默认关闭、策略加载和关闭后的兼容性一致。无自动模式的业务不新增 PVC 或调度门 |
| 动态 CSI 与 local PV | 覆盖 `Immediate` 与 `WaitForFirstConsumer`，后者在 PVC 仍 Pending 时放行。混合多个 CSI 数据卷时根盘只命中目标 PV |
| 持久化主流程 | 只提交第 1.1 节的 Pod，记录 PVC UID、PV 名并写入 `/order-id.txt`。重启容器、删除并同名重建 Pod，确认 Pod UID 换代、PVC UID 与 PV 不变、文件内容一致 |
| 隔离与异常 | StatefulSet 两副本写不同内容，缩扩容后各自读回。未选中的 sidecar 看不到标记文件。错 UID、PVC 删后同名重建、`persistent-rootfs-wrapper` 未注册、旧租约、镜像不匹配和不支持的文件系统均严格 fail-closed，不能启动目标容器、回退临时根目录或清空数据 |
| 回归 | 普通 Pod、手动 PVC、`rootfs.spec`、多卷定位、存储异常后的租约恢复均通过。不同 runtime 与存储组合分别记录验证范围 |
