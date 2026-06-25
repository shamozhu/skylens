# 天镜 SkyLens — 多机房分布式基础设施可观测平台

> 一台服务器，掌控万级节点。SkyLens 是基于 VictoriaMetrics 栈构建的轻量级、高性能可观测平台，专为大规模 x86 / ARM 混合集群设计，提供多机房统一采集、秒级告警、智能通知与开箱即用的 Grafana 看板，让复杂基础设施的每一丝异常都无处遁形。

## 1. 系统架构

采用经典的 "采集 → 存储 → 展示 → 告警" 四层架构，所有容器运行在 `network-logs` bridge 网络上。

```mermaid
flowchart TD
    subgraph Targets [监控目标]
        T1[x86 服务器群 ≤100]
        T2[ARM 设备群 ≤10000]
        T3[信令服务 / 异地监控]
    end

    subgraph Collection [采集层]
        VA_X[vmagent-x86: 采集 x86]
        VA1[vmagent-arm-1: 采集 ARM-1]
        VA2[vmagent-arm-2: 采集 ARM-2]
        VA3[vmagent-arm-3: 采集 ARM-3]
        VA4[vmagent-arm-4: 采集 ARM-4]
        VA5[vmagent-arm-5: 采集 ARM-5]
        JE[json-exporter: JSON→Prometheus 代理]
    end

    subgraph Discovery [服务发现]
        TD[target-discovery: 设备自动发现 + 规则管理]
    end

    subgraph Storage [存储层]
        VM[(VictoriaMetrics: 指标存储)]
        VL[(VictoriaLogs: 日志存储)]
    end

    subgraph Visualization [展示层]
        GR[Grafana 看板]
    end

    subgraph Alerting [告警层]
        VMA[vmalert: 告警规则引擎]
        AM[Alertmanager: 告警路由]
        WH[wechat-webhook: 企微通知转发]
    end

    T1 -->|Node Exporter :9100| VA_X
    T2 -->|Node Exporter :9100| VA1 & VA2 & VA3 & VA4 & VA5
    T2 -.->|Health-check :8999| JE
    JE --> VA1 & VA2 & VA3 & VA4 & VA5
    T3 --> VA_X
    TD -->|http_sd| VA_X & VA1 & VA2 & VA3 & VA4 & VA5
    TD -->|规则文件| VMA
    VA_X & VA1 & VA2 & VA3 & VA4 & VA5 -->|Remote Write| VM
    VM -->|Data Source| GR
    VL -->|Loki 兼容| GR
    VM -->|Query| VMA
    VMA -->|Alert| AM
    AM -->|Webhook| WH
    WH -->|Markdown| 企微群
```

### 采集链路说明

| 采集路径 | 说明 |
|----------|------|
| x86 → vmagent-x86 | 通过 `basic_auth` 认证采集 node_exporter (:9100) |
| ARM → vmagent-arm-N | 采集 node_exporter (:9100) + health-check (:8999) |
| ARM health-check | vmagent → json-exporter:9107/probe → ARM:8999/health-check → 转 Prometheus 指标 |
| 信令服务 → vmagent | 通过 json-exporter 采集信令服务健康检查端点 |
| 异地监控 → vmagent | 跨机房公网探测其他机房监控服务器存活状态 |

---

## 2. 多机房部署架构

每个机房部署一套独立的监控栈，共享同一套代码，仅 `datacenters/<dc>/` 目录下的配置不同。通过 `deploy.sh` 脚本创建符号链接激活当前机房配置。

```mermaid
flowchart LR
    subgraph DC_TEST1 [实验室]
        direction TB
        VM1[VictoriaMetrics + Grafana + vmagent 群]
    end

    subgraph DC_CS1 [示例机房1]
        direction TB
        VM2[VictoriaMetrics + Grafana + vmagent 群]
    end

    subgraph DC_DW1 [示例机房2]
        direction TB
        VM3[VictoriaMetrics + Grafana + vmagent 群]
    end

    VM1 -.->|公网探测| VM2 & VM3
    VM2 -.->|公网探测| VM1 & VM3
    VM3 -.->|公网探测| VM1 & VM2
```

### 支持的机房

| 机房标识 | 名称 | 配置目录 | DATA_ROOT | 网络子网 |
|----------|------|----------|-----------|----------|
| `lab` | 实验室 | `datacenters/lab/` | `/data` | 10.20.0.0/16 |
| `dc1` | 示例机房1 | `datacenters/dc1/` | `/data1` | 10.10.0.0/16 |
| `dc2` | 示例机房2 | `datacenters/dc2/` | `/data` | 10.10.0.0/16 |

### 规模支持

| 类型 | 上限 | vmagent 实例 | 采集间隔 |
|------|------|-------------|----------|
| x86 服务器 | ≤100 台 | vmagent-x86 (1 个) | 15s |
| ARM 设备 | ≤10,000 台 | vmagent-arm-1~5 (5 个，每组 ≤2,000 台) | 15s |
| ARM health-check | 同上 | 同 vmagent-arm-N | 60s |

---

## 3. 组件说明

| 组件名称 | 版本 | 说明 | 端口 (宿主机) |
|:---|:---|:---|:---|
| **VictoriaMetrics** | v1.136.0 | 时序数据库，默认数据保留 **12 个月** | 9100 |
| **VictoriaLogs** | v1.48.0 | 日志数据库，默认数据保留 **12 个月** | 9101 |
| **Grafana** | 12.1.0 | 监控看板，数据源与 Dashboard 通过 provisioning 自动配置 | 9102 |
| **vmagent** | v1.138.0 | 指标采集代理，分 6 个容器并行工作（1 x86 + 5 ARM） | 9109 |
| **vmalert** | v1.138.0 | 告警规则引擎，从 VictoriaMetrics 查询指标评估规则 | 9103 |
| **Alertmanager** | v0.28.1 | 告警路由与通知，按机房/告警类型路由到不同企微群 | 9104 |
| **wechat-webhook** | v1.3.4 | 企微通知转发（自研 Go），支持多通道、汇总模式、分片发送 | 9105 |
| **target-discovery** | v1.0.2 | 设备自动发现 + 告警规则管理（自研 Go） | 9106 |
| **json-exporter** | v0.7.0 | JSON 端点到 Prometheus 指标的转换代理 | 9107 |
| **init-volume** | - | 数据卷权限初始化容器（一次性运行） | - |
| **test-node-exporter** | v1.9.1 | 测试用 node_exporter（仅 `--test` 模式启动） | 9108 |

### 自研服务

#### target-discovery（设备发现 + 规则管理）

Go 语言开发，提供以下能力：

- **设备自动发现**：从设备管理 API 获取设备列表，按 IP Hash 取模分组到多个 vmagent 实例
- **Token 管理**：支持 xToken 自动登录获取 + 缓存（默认 110 分钟过期），兼容静态 Token
- **x86 兜底**：API 无 x86 设备时自动回退到静态 JSON 文件
- **告警规则管理**：REST API 支持 CRUD 操作 + 从 Grafana 同步规则（原子化写入）
- **健康检查**：`GET /health` 返回服务状态与 Token 有效性
- **缓存失效**：`POST /cache/invalidate` 强制刷新设备缓存与 Token

**API 端点：**

| 方法 | 路径 | 说明 |
|------|------|------|
| GET | `/api/targets/x86` | 获取 x86 设备列表（file_sd 格式） |
| GET | `/api/targets/arm-{1~5}` | 获取指定分组的 ARM 设备列表 |
| GET | `/health` | 健康检查 |
| POST | `/cache/invalidate` | 刷新缓存与 Token |
| GET | `/api/rules/list` | 列出所有规则文件 |
| GET | `/api/rules/{group}` | 获取指定规则文件内容 |
| POST | `/api/rules/{group}` | 创建/更新规则文件（YAML） |
| DELETE | `/api/rules/{group}` | 删除规则文件 |
| POST | `/api/rules/sync-grafana` | 从 Grafana 同步规则到 vmalert |

#### wechat-webhook（企微通知转发）

Go 语言开发，接收 Alertmanager 原生通知格式，转换为企微 Markdown 消息发送：

- **多通道路由**：通过 URL 参数 `?channel=<dc>` 匹配不同机房企微群
- **智能模式切换**：告警数 ≤ `SUMMARY_THRESHOLD`(默认 20) 发送明细，超过则发送汇总
- **明细分片**：单条消息超长时按 UTF-8 安全边界自动分片，每片标注 "第 X/Y 批"
- **汇总模式**：按 alertname 分组，展示严重级别分布、机房分布、时间段、Top-N 样例 + Grafana 跳转链接
- **限频器**：令牌桶算法，默认 20 条/分钟
- **指数退避重试**：默认 3 次重试，基础延迟 1s（1s→2s→4s）
- **告警名称映射**：`camelToKebab` 自动将 PascalCase 告警名转为 kebab-case 作为 Grafana Dashboard UID

---

## 4. 目录结构

```text
monitoring-vm/
├── docker-compose.yml              # 主部署文件（统一模板）
├── deploy.sh                       # 多机房部署脚本
├── datacenters/                    # 多机房配置
│   ├── lab/
│   │   ├── .env                    # 机房环境变量
│   │   ├── vmagent/                # vmagent 配置文件 (file + http 双模式)
│   │   │   ├── vmagent-x86.yml
│   │   │   ├── vmagent-x86-http.yml
│   │   │   ├── vmagent-arm-1.yml
│   │   │   ├── vmagent-arm-1-http.yml
│   │   │   └── ... (arm-2~5 同理)
│   │   └── targets/                # 监控目标 IP 列表 (file 模式)
│   │       ├── targets-x86.json
│   │       └── targets-arm-1.json ... (arm-2~5 同理)
│   ├── dc1/                        # 示例机房1 (结构同 lab)
│   └── dc2/                        # 示例机房2 (结构同 lab)
├── vmalert/rules/                  # 告警规则（所有机房共享）
│   ├── arm-server-down.yml
│   ├── arm-server-disk.yml
│   ├── x86-server-down.yml
│   ├── x86-server-disk.yml
│   ├── container-network.yml
│   ├── signaling-service-health.yml
│   └── cross-dc-monitor-down.yml
├── alertmanager/
│   ├── alertmanager.yml            # 告警路由配置（所有机房共享）
│   └── templates/                  # 告警模板目录
├── grafana/provisioning/
│   ├── dashboards/                 # 自动加载的 Dashboard JSON
│   │   ├── dashboards.yml          # Dashboard provisioning 配置
│   │   ├── arm-server-down.json
│   │   ├── arm-disk-usage-over-95.json
│   │   ├── x86-server-down.json
│   │   ├── x86-disk-usage-over-95.json
│   │   ├── container-network-status.json
│   │   ├── signaling-service-down.json
│   │   ├── signaling-service-unhealthy.json
│   │   ├── cross-dc-monitor-down.json
│   │   ├── linux-host.json
│   │   └── linux-host-detail.json
│   └── datasources/
│       └── datasources.yml         # 数据源自动配置
├── json_exporter/
│   └── config.yml                  # JSON→Prometheus 指标映射规则
├── target-discovery/               # 自研 Go 服务：设备发现 + 规则管理
│   ├── main.go
│   ├── go.mod / go.sum
│   └── Dockerfile
├── wechat-webhook/                 # 自研 Go 服务：企微通知转发
│   ├── main.go
│   ├── main_test.go
│   ├── go.mod / go.sum
│   └── Dockerfile
├── docs/                           # 技术文档
│   ├── device-api-spec.md          # 设备管理 API 接口规范
│   ├── SHARDING-REFACTOR.md        # 分片发送重构文档
│   ├── SUMMARY-MODE-REFACTOR.md    # 汇总模式重构文档
│   └── memory/                     # 开发记录
└── .gitignore
```

---

## 5. 快速开始

### 5.1 启动服务

```bash
# 启动实验室机房（仅 x86 采集）
./deploy.sh lab up

# 启动示例机房1（x86 + 5 个 ARM 采集，最大 10,000 台）
./deploy.sh dc1 up --arm 5

# 启动示例机房2（x86 + 3 个 ARM + 测试容器）
./deploy.sh dc2 up --arm 3 --test

# 启动并使用 API 自动发现模式
./deploy.sh lab up --arm 5 --targets-mode http
```

### 5.2 其他操作

```bash
# 停止并移除所有服务
./deploy.sh lab down

# 停止指定服务（不移除容器）
./deploy.sh lab stop vmagent-x86

# 重启服务
./deploy.sh lab restart

# 重建服务（停止并重新创建容器）
./deploy.sh lab recreate vmalert

# 查看服务状态
./deploy.sh lab ps

# 查看服务日志
./deploy.sh lab logs vmalert
```

### 5.3 deploy.sh 完整用法

```
用法: ./deploy.sh <datacenter> [action] [service...] [--arm N] [--test] [--targets-mode file|http]

datacenter:  lab / dc1 / dc2

action:
  up        启动服务 (默认)
  down      停止并移除所有服务
  stop      停止指定服务 (不移除容器)
  restart   重启服务
  recreate  重建服务 (停止并重新创建容器)
  ps        查看服务状态
  logs      查看服务日志

service:    指定要操作的服务名，可多个
            如: victoriametrics grafana vmagent-x86 vmalert

选项:
  --arm N           启动 N 个 ARM vmagent 容器 (1-5，默认 0，仅启动 x86)
  --test            启动测试用 node-exporter 容器
  --targets-mode    targets 发现模式 (覆盖 .env 中的 TARGETS_MODE)
                    file - 使用静态 JSON 文件 (默认)
                    http  - 通过设备管理 API 自动发现
```

---

## 6. 配置指南

### 6.1 机房环境变量 (.env)

每个机房的 `.env` 文件位于 `datacenters/<dc>/.env`，包含以下配置项：

#### 基础配置

| 变量 | 说明 | 示例 |
|------|------|------|
| `DC_NAME` | 机房标识 | `lab` |
| `DC_LABEL` | 机房中文名 | `实验室` |
| `DATA_ROOT` | 数据存储根目录 | `/data` 或 `/data1` |
| `VM_RETENTION_PERIOD` | 数据保留月数 | `12` |
| `NETWORK_SUBNET` | Docker 网络子网 | `10.10.0.0/16` |
| `GRAFANA_ADMIN_PASSWORD` | Grafana 管理密码 | `admin` |
| `VMALERT_EXTERNAL_URL` | vmalert 外部访问地址 | `http://192.0.2.10:9103` |

#### 企微通知配置

| 变量 | 说明 | 示例 |
|------|------|------|
| `WECHAT_WEBHOOK_URL` | 默认企微 Webhook 地址 | `https://qyapi.weixin.qq.com/...` |
| `WECHAT_CHANNELS` | 多通道路由（`名称:URL` 逗号分隔） | `lab:https://...,dc1:https://...` |
| `SUMMARY_THRESHOLD` | 汇总模式阈值（超过则汇总） | `20` |
| `GRAFANA_BASE_URL` | Grafana 外部地址（汇总模式跳转链接） | `http://192.0.2.10:9102` |
| `RETRY_COUNT` | 发送重试次数 | `3` |
| `RETRY_BASE_DELAY` | 重试基础延迟 | `1s` |
| `SEND_RATE_LIMIT` | 每分钟发送上限 | `20` |
| `MAX_CONTENT_LEN` | 单条消息最大字节数 | `3900` |

#### Targets 发现配置

| 变量 | 说明 | 默认值 |
|------|------|--------|
| `TARGETS_MODE` | 发现模式：`file` / `http` | `file` |
| `DEVICE_API_URL` | 设备管理 API 地址（http 模式） | - |
| `DEVICE_API_TOKEN` | API 静态 Token（可选） | - |
| `AUTH_URL` | 认证服务地址（xToken 自动获取） | - |
| `AUTH_USER` | 登录用户名 | - |
| `AUTH_PASSWORD` | 登录密码 | - |
| `AUTH_AREA_CODE` | 区域编码 | `86` |
| `TOKEN_EXPIRE_MINUTES` | Token 缓存过期时间（分钟） | `110` |
| `ARM_GROUP_COUNT` | ARM 分组数量 | `5` |
| `TARGETS_REFRESH_INTERVAL` | 刷新间隔 | `30s` |

#### x86 认证配置

| 变量 | 说明 |
|------|------|
| `X86_BASIC_AUTH_USER` | x86 node_exporter 认证用户名 |
| `X86_BASIC_AUTH_PASS` | x86 node_exporter 认证密码 |

### 6.2 Targets 发现模式

支持两种 targets 发现方式，通过 `TARGETS_MODE` 或 `--targets-mode` 参数控制：

#### file 模式（默认，传统方式）

- vmagent 通过 `file_sd_configs` 读取静态 JSON 文件
- 配置文件：`datacenters/<dc>/vmagent/vmagent-{x86,arm-1~5}.yml`
- 手动维护 `datacenters/<dc>/targets/targets-*.json`
- 修改后需重启 vmagent 容器生效

#### http 模式（API 自动发现）

- vmagent 通过 `http_sd_configs` 定期从 target-discovery 服务拉取 targets
- 配置文件：`datacenters/<dc>/vmagent/vmagent-{x86,arm-1~5}-http.yml`
- target-discovery 从设备管理 API 获取设备列表，按 IP hash 取模分组
- 自动刷新，设备增减无需重启 vmagent

**分组算法：** `group_index = md5(ip) % ARM_GROUP_COUNT + 1`

### 6.3 添加监控目标

**file 模式** — 在 `datacenters/<dc>/targets/` 对应的 JSON 文件中添加：

x86 目标 (`targets-x86.json`)：
```json
[
    {
        "targets": ["192.0.2.4:9100"],
        "labels": { "job": "x86-01", "project": "example-project" }
    }
]
```

ARM 目标 (`targets-arm-1.json` ~ `targets-arm-5.json`)，每组不超过 2,000 台：
```json
[
    {
        "targets": ["198.51.100.1:9100"],
        "labels": { "job": "arm-01", "project": "example-project" }
    }
]
```

修改后重启对应的 vmagent 容器即可生效：`./deploy.sh <dc> restart vmagent-arm-1`

**http 模式** — 设备在设备管理后端维护，target-discovery 自动同步，无需手动操作。

### 6.4 新增机房

1. 创建机房配置目录：
   ```bash
   mkdir -p datacenters/newdc/vmagent datacenters/newdc/targets
   ```

2. 复制并编辑 `.env` 文件：
   ```bash
   cp datacenters/lab/.env datacenters/newdc/.env
   # 修改 DC_NAME、DC_LABEL、DATA_ROOT、WECHAT_CHANNELS 等
   ```

3. 复制并修改 vmagent 配置：
   ```bash
   cp datacenters/lab/vmagent/*.yml datacenters/newdc/vmagent/
   # 修改每个 yml 中的 datacenter / datacenter_name 字段
   ```

4. 创建 targets 文件：
   ```bash
   cp datacenters/lab/targets/*.json datacenters/newdc/targets/
   # 填入实际的 IP 地址
   ```

5. 在 `alertmanager/alertmanager.yml` 中添加新机房的路由规则

6. 启动：
   ```bash
   ./deploy.sh newdc up --arm 5
   ```

### 6.5 配置多通道告警

在 `datacenters/<dc>/.env` 中配置 `WECHAT_CHANNELS`：
```env
WECHAT_CHANNELS=lab:https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=key1,dc1:https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=key2
```

未匹配通道的告警会回退到 `WECHAT_WEBHOOK_URL` 默认通道。

### 6.6 数据存储目录 (DATA_ROOT)

所有持久化数据采用绑定挂载到主机目录，路径由各机房 `.env` 中的 `DATA_ROOT` 变量控制：

```
${DATA_ROOT}/monitoring-vm/
├── victoriametrics/        # 时序指标数据（UID 65534）
├── victorialogs/           # 日志数据（UID 65534）
├── grafana/                # Grafana 配置/Dashboard（UID 472）
└── vmagent/
    ├── x86/                # vmagent-x86 采集缓冲队列
    ├── arm1/ ... arm5/     # 各 ARM vmagent 采集缓冲队列
```

容器启动时 `init-volume` 会自动创建上述子目录并设置正确的属主。`deploy.sh` 启动前会校验 `DATA_ROOT` 必须设置且不能为 `/`。

### 6.7 数据保留周期

通过 `.env` 中的 `VM_RETENTION_PERIOD` 参数控制，默认值为 `12`（12 个月）。

---

## 7. 告警体系

### 7.1 告警规则

所有告警规则文件位于 `vmalert/rules/` 目录，各机房共享。修改后 vmalert 会通过 `--configCheckInterval=30s` 自动热加载。

| 规则文件 | 告警名称 | 级别 | 持续时间 | 说明 |
|----------|----------|------|----------|------|
| `arm-server-down.yml` | ARMServerDown | critical | 5m | ARM 设备 node_exporter + health-check 同时离线 |
| `arm-server-disk.yml` | ARMDiskUsageHigh | warning | 1m | ARM 磁盘使用率 > 95%（`/` 和 `/userdata`） |
| `x86-server-down.yml` | X86ServerDown | critical | 1m | x86 服务器离线 |
| `x86-server-disk.yml` | X86DiskUsageHigh | warning | 1m | x86 磁盘使用率 > 95%（`/` 和 `/data`） |
| `container-network.yml` | ContainerIntranetUnreachable | warning | 15m | 云机内网不可达 |
| `container-network.yml` | ContainerInternetUnreachable | warning | 15m | 云机外网不可达 |
| `container-network.yml` | ContainerNetworkProbeStale | warning | 5m | 网络探测数据过期（>5 分钟未更新） |
| `signaling-service-health.yml` | SignalingServiceDown | critical | 1m | 信令服务健康检查端点不可达 |
| `signaling-service-health.yml` | SignalingServiceUnhealthy | critical | 1m | 信令服务返回非 200 |
| `cross-dc-monitor-down.yml` | CrossDCMonitorDown | critical | 2m | 异地监控服务器公网探测不可达 |

### 7.2 告警路由

Alertmanager 配置在 `alertmanager/alertmanager.yml`，按 `alertname + datacenter` 分组路由：

| 告警类型 | group_wait | repeat_interval | 说明 |
|----------|------------|-----------------|------|
| 宕机/离线告警 | 15s | 30m | ARMServerDown, X86ServerDown, SignalingService*, CrossDCMonitorDown |
| 其他告警 | 15s | 2h | 磁盘、网络等告警 |
| 默认 | 30s | 1h | 未匹配的告警 |

每个机房告警路由到独立的企微群（`wechat-lab` / `wechat-dc1` / `wechat-dc2`），未匹配的回退到默认通道。

### 7.3 告警通知格式

wechat-webhook 支持两种通知模式：

**明细模式**（告警数 ≤ 20 条）：
- 每条告警单独渲染，包含状态图标（🔴严重 / 🟠警告 / 🟢恢复）、摘要、机房、时间、描述
- 超长消息自动分片，每片标注 "第 X/Y 批（共 N 条）"

**汇总模式**（告警数 > 20 条）：
- 按 alertname 分组，每组展示：标题 + 条数、严重级别分布、机房分布、时间段、Top-5 样例
- 包含 Grafana Dashboard 跳转链接（通过 `camelToKebab` 自动映射 alertname → Dashboard UID）

### 7.4 Grafana Dashboards

| Dashboard | UID | 对应告警 |
|-----------|-----|----------|
| arm-server-down | `arm-server-down` | ARMServerDown |
| arm-disk-usage-over-95 | `arm-disk-usage-over-95` | ARMDiskUsageHigh |
| x86-server-down | `x86-server-down` | X86ServerDown |
| x86-disk-usage-over-95 | `x86-disk-usage-over-95` | X86DiskUsageHigh |
| container-network-status | `container-network-status` | ContainerIntranet/InternetUnreachable, ContainerNetworkProbeStale |
| signaling-service-down | `signaling-service-down` | SignalingServiceDown |
| signaling-service-unhealthy | `signaling-service-unhealthy` | SignalingServiceUnhealthy |
| cross-dc-monitor-down | `cross-dc-monitor-down` | CrossDCMonitorDown |
| linux-host | `linux-host` | 通用主机概览 |
| linux-host-detail | `linux-host-detail` | 通用主机详情 |

### 7.5 数据源配置

Grafana 通过 provisioning 自动配置 3 个数据源（`grafana/provisioning/datasources/datasources.yml`）：

| 数据源 | 类型 | URL | 说明 |
|--------|------|-----|------|
| VictoriaMetrics | prometheus | `http://victoriametrics:9100` | 默认数据源，支持告警管理 |
| VictoriaLogs | loki | `http://victorialogs:9101/user/0/loki` | Loki 兼容模式接入 |
| Alertmanager | alertmanager | `http://alertmanager:9104` | 告警状态管理 |

---

## 8. 采集架构详解

### 8.1 x86 采集

- vmagent-x86 通过 `basic_auth` 认证采集 x86 服务器的 node_exporter (:9100)
- job 名称：`x86-01`
- 采集间隔：15s
- `instance` 标签仅保留 IP（去掉端口）

### 8.2 ARM 采集

每个 vmagent-arm-N 同时采集两类指标：

**node_exporter 指标** (job: `arm-01` ~ `arm-05`)：
- 直接采集 ARM 设备 :9100 端口
- 采集间隔：15s

**health-check 指标** (job: `arm-health-check-01` ~ `arm-health-check-05`)：
- 通过 json-exporter 代理采集 ARM 设备 :8999 端点的 `/health-check`
- 采集间隔：60s，超时 30s
- 采集链路：vmagent → json-exporter:9107/probe?target=ARM:8999/health-check → ARM
- 产生的指标：`health_check_code`、`health_check_version_code`（含 running_env/build_tag/build_time/device_id 标签）

### 8.3 容器网络监控

通过 ARM 设备上的自定义脚本采集 Docker 容器网络可达性指标，指标前缀为 `docker_container_network_`：
- `docker_container_network_intranet_reachable` — 内网可达性
- `docker_container_network_internet_reachable` — 外网可达性
- `docker_container_network_probe_timestamp_seconds` — 探测时间戳

容器标签格式为 `vp<slot>-<name>`，通过 `label_replace` 提取槽位号（如 `vp3-xxx` → `3号槽位`）。

---

## 9. 运维操作

### 9.1 修改告警规则

1. 编辑 `vmalert/rules/` 下的 YAML 文件
2. vmalert 通过 `--configCheckInterval=30s` 自动热加载，无需重启
3. 也可通过 target-discovery API 动态管理：`POST /api/rules/{group}`

### 9.2 修改 Alertmanager 配置

编辑 `alertmanager/alertmanager.yml` 后重建容器：
```bash
./deploy.sh <dc> recreate alertmanager
```

### 9.3 修改 Grafana Dashboard

Dashboard JSON 文件在 `grafana/provisioning/dashboards/` 下，Grafana 每 30 秒自动扫描更新。支持 UI 修改回写（`allowUiUpdates: true`）。

### 9.4 指标维护

```bash
# 查询某指标的所有 series
curl http://192.0.2.10:9100/prometheus/api/v1/series -d 'match[]=node_cpu_scaling_frequency_hertz' | jq
```

### 9.5 刷新 target-discovery 缓存

```bash
# 强制刷新设备缓存与 Token
curl -X POST http://localhost:9106/cache/invalidate

# 查看健康状态
curl http://localhost:9106/health | jq
```

### 9.6 从 Grafana 同步告警规则到 vmalert

```bash
curl -X POST http://localhost:9106/api/rules/sync-grafana | jq
```

同步的规则文件会以 `grafana-` 前缀命名，避免覆盖手工维护的规则文件。

---
