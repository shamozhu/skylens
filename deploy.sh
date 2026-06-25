#!/bin/bash
set -e

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR"

# ============================================
# monitoring-vm 多机房部署脚本
# 用法: ./deploy.sh <datacenter> [action] [--arm N] [--test]
# 示例: ./deploy.sh lab up --arm 3
#       ./deploy.sh dc1 up --arm 5 --test
#       ./deploy.sh dc2 down
# ============================================

ARM_COUNT=0
ENABLE_TEST=false
TARGETS_MODE=""
DC=""
ACTION=""
SERVICES=""

while [ $# -gt 0 ]; do
    case "$1" in
        --arm)
            ARM_COUNT="$2"
            shift 2
            ;;
        --test)
            ENABLE_TEST=true
            shift
            ;;
        --targets-mode)
            TARGETS_MODE="$2"
            shift 2
            ;;
        -h|--help)
            usage
            ;;
        *)
            if [ -z "$DC" ]; then
                DC="$1"
            elif [ -z "$ACTION" ]; then
                ACTION="$1"
            else
                SERVICES="$SERVICES $1"
            fi
            shift
            ;;
    esac
done

ACTION=${ACTION:-up}

usage() {
    echo "用法: $0 <datacenter> [action] [service...] [--arm N] [--test] [--targets-mode file|http]"
    echo ""
    echo "datacenter:"
    ls -d datacenters/*/ 2>/dev/null | sed 's|datacenters/||;s|/||' | while read dc; do
        echo "  $dc"
    done
    echo ""
    echo "action:"
    echo "  up       启动服务 (默认)"
    echo "  down     停止并移除所有服务"
    echo "  stop     停止指定服务 (不移除容器)"
    echo "  restart  重启服务"
    echo "  recreate 重建服务 (停止并重新创建容器)"
    echo "  ps       查看服务状态"
    echo "  logs     查看服务日志"
    echo ""
    echo "service:   指定要操作的服务名，可多个 (支持 up/restart/recreate/ps/logs)"
    echo "           如: victoriametrics grafana vmagent-x86 vmalert"
    echo ""
    echo "选项:"
    echo "  --arm N           启动 N 个 ARM vmagent 容器 (1-5，默认 0，仅启动 x86)"
    echo "                    每个 ARM 容器最多采集 2,000 台设备"
    echo "                    --arm 1  启动 vmagent-arm-1"
    echo "                    --arm 3  启动 vmagent-arm-1/2/3"
    echo "                    --arm 5  启动全部 ARM 容器 (最大 10,000 台)"
    echo "  --test            启动测试用 node-exporter 容器"
    echo "  --targets-mode    targets 发现模式 (覆盖 .env 中的 TARGETS_MODE):"
    echo "                    file  - 使用静态 JSON 文件 (默认)"
    echo "                    http  - 通过设备管理 API 自动发现"
    echo ""
    echo "示例:"
    echo "  $0 lab up                                      # 启动所有服务"
    echo "  $0 lab up grafana                              # 仅启动 Grafana"
    echo "  $0 lab up victoriametrics grafana              # 启动指定服务"
    echo "  $0 lab up --arm 2                              # 启动 x86 + 2 个 ARM"
    echo "  $0 dc1 up --arm 5                                # 启动全部 (≤10,000 台 ARM)"
    echo "  $0 lab up --arm 2 --test                       # 同时启动测试容器"
    echo "  $0 dc1 up --arm 5 --targets-mode http            # 启动并使用 API 自动发现"
    echo "  $0 lab stop vmagent-x86                        # 停止指定服务"
    echo "  $0 lab restart vmagent-x86                     # 重启指定服务"
    echo "  $0 lab recreate vmagent-x86                    # 重建指定服务"
    echo "  $0 lab logs vmalert                            # 查看指定服务日志"
    echo "  $0 dc2 down                                      # 停止并移除所有服务"
    exit 1
}

if [ -z "$DC" ]; then
    usage
fi

if [ ! -d "datacenters/$DC" ]; then
    echo "错误: 机房配置目录 datacenters/$DC 不存在"
    echo ""
    echo "可用机房:"
    ls -d datacenters/*/ 2>/dev/null | sed 's|datacenters/||;s|/||' | while read dc; do
        echo "  $dc"
    done
    exit 1
fi

if [ ! -f "datacenters/$DC/.env" ]; then
    echo "错误: datacenters/$DC/.env 不存在"
    exit 1
fi

if [ "$ARM_COUNT" -lt 0 ] || [ "$ARM_COUNT" -gt 5 ] 2>/dev/null; then
    echo "错误: --arm 参数必须为 0-5 的整数"
    exit 1
fi

# 保存命令行指定的值（优先于 .env）
_CLI_TARGETS_MODE="$TARGETS_MODE"

# 加载机房配置
set -a
source datacenters/$DC/.env
set +a

# 命令行 --targets-mode 优先于 .env 中的配置
if [ -n "$_CLI_TARGETS_MODE" ]; then
    TARGETS_MODE="$_CLI_TARGETS_MODE"
fi
if [ -z "$TARGETS_MODE" ]; then
    TARGETS_MODE=file
fi
export TARGETS_MODE

# 校验 TARGETS_MODE
if [ "$TARGETS_MODE" != "file" ] && [ "$TARGETS_MODE" != "http" ]; then
    echo "错误: --targets-mode 必须为 file 或 http"
    exit 1
fi

# 根据 TARGETS_MODE 设置 vmagent 配置文件后缀
if [ "$TARGETS_MODE" = "http" ]; then
    export VMAGENT_CONFIG_SUFFIX="-http"
    # 解析刷新间隔秒数（如 30s → 25，留出余量给缓存）
    TARGETS_REFRESH_INTERVAL_SECONDS=${TARGETS_REFRESH_INTERVAL%s}
    TARGETS_REFRESH_INTERVAL_SECONDS=$((TARGETS_REFRESH_INTERVAL_SECONDS - 5))
    [ "$TARGETS_REFRESH_INTERVAL_SECONDS" -lt 10 ] && TARGETS_REFRESH_INTERVAL_SECONDS=10
    export TARGETS_REFRESH_INTERVAL_SECONDS
else
    export VMAGENT_CONFIG_SUFFIX=""
fi

# 校验 DATA_ROOT 必须设置
if [ -z "$DATA_ROOT" ]; then
    echo "错误: DATA_ROOT 未设置，请在 datacenters/$DC/.env 中配置 DATA_ROOT"
    echo "  示例机房1: DATA_ROOT=/data1"
    echo "  其它示例机房: DATA_ROOT=/data"
    exit 1
fi
if [ "$DATA_ROOT" = "/" ]; then
    echo "错误: DATA_ROOT 不能为 /，请配置为 /data 或 /data1"
    exit 1
fi

echo "============================================"
echo " 机房: $DC (${DC_LABEL:-$DC})"
echo " 操作: $ACTION"
if [ -n "$SERVICES" ]; then
    echo " 指定服务:$SERVICES"
fi
echo " ARM 容器数: $ARM_COUNT"
echo " 测试容器: $ENABLE_TEST"
echo " Targets 模式: $TARGETS_MODE"
echo "============================================"
echo " DC_NAME: $DC_NAME"
echo " DC_LABEL: $DC_LABEL"
echo " VMALERT_EXTERNAL_URL: $VMALERT_EXTERNAL_URL"
echo " DATA_ROOT: $DATA_ROOT (-> ${DATA_ROOT}/monitoring-vm/)"
if [ "$TARGETS_MODE" = "http" ]; then
echo " DEVICE_API_URL: $DEVICE_API_URL"
echo " ARM_GROUP_COUNT: ${ARM_GROUP_COUNT:-5}"
echo " VMAGENT_CONFIG_SUFFIX: $VMAGENT_CONFIG_SUFFIX"
fi
echo ""

# 创建运行时符号链接
ln -sfn "$PWD/datacenters/$DC/vmagent" "$PWD/vmagent-active"
ln -sfn "$PWD/datacenters/$DC/targets" "$PWD/targets-active"

echo "配置链接:"
echo " vmagent-active -> datacenters/$DC/vmagent"
echo " targets-active -> datacenters/$DC/targets"
echo ""

# 构建 docker compose profile 参数
PROFILE_ARGS=""
if [ "$ARM_COUNT" -ge 1 ]; then
    PROFILE_ARGS="$PROFILE_ARGS --profile arm${ARM_COUNT}"
fi
if [ "$ENABLE_TEST" = true ]; then
    PROFILE_ARGS="$PROFILE_ARGS --profile test"
fi
if [ "$TARGETS_MODE" = "http" ]; then
    PROFILE_ARGS="$PROFILE_ARGS --profile http-discovery"
fi

# down/ps/logs 需要包含所有可能的 profile 以确保操作完整
ALL_PROFILES="--profile arm1 --profile arm2 --profile arm3 --profile arm4 --profile arm5 --profile test --profile http-discovery"

# 执行 docker compose
case $ACTION in
    up)
        if [ -n "$SERVICES" ]; then
            echo "启动指定服务:$SERVICES"
        else
            echo "启动监控服务..."
            echo "  [x86] vmagent-x86"
            for i in $(seq 1 "$ARM_COUNT"); do
                echo "  [ARM] vmagent-arm-$i"
            done
            if [ "$TARGETS_MODE" = "http" ]; then
                echo "  [发现] target-discovery (API 自动发现模式)"
            else
                echo "  [发现] file 模式 (静态 JSON 文件)"
            fi
            if [ "$ENABLE_TEST" = true ]; then
                echo "  [TEST] test-node-exporter"
            fi
        fi
        echo ""
        docker compose $PROFILE_ARGS up -d $SERVICES
        if [ -z "$SERVICES" ]; then
            echo ""
            echo "服务已启动! 访问:"
            echo "  VictoriaMetrics: http://localhost:9100"
            echo "  VictoriaLogs:    http://localhost:9101"
            echo "  Grafana:         http://localhost:9102"
            echo "  vmalert:         http://localhost:9103"
            echo "  Alertmanager:    http://localhost:9104"
            echo "  wechat-webhook:  http://localhost:9105"
            echo "  target-discovery:http://localhost:9106"
            echo "  json-exporter:   http://localhost:9107"
        fi
        ;;
    down)
        if [ -n "$SERVICES" ]; then
            echo "警告: down 操作不支持指定服务，将停止并移除所有服务"
            echo "  如需停止指定服务，请使用: $0 $DC stop$SERVICES"
            echo ""
        fi
        echo "停止并移除所有服务..."
        docker compose $ALL_PROFILES down
        ;;
    stop)
        if [ -n "$SERVICES" ]; then
            echo "停止指定服务:$SERVICES"
        else
            echo "停止所有服务..."
        fi
        docker compose $ALL_PROFILES stop $SERVICES
        ;;
    restart)
        if [ -n "$SERVICES" ]; then
            echo "重启指定服务:$SERVICES"
        else
            echo "重启监控服务..."
        fi
        docker compose $PROFILE_ARGS restart $SERVICES
        ;;
    recreate)
        if [ -n "$SERVICES" ]; then
            echo "重建指定服务:$SERVICES"
        else
            echo "重建监控服务..."
        fi
        docker compose $PROFILE_ARGS up -d --force-recreate $SERVICES
        ;;
    ps)
        docker compose $ALL_PROFILES ps $SERVICES
        ;;
    logs)
        docker compose $ALL_PROFILES logs --tail=50 $SERVICES
        ;;
    *)
        echo "未知操作: $ACTION"
        usage
        ;;
esac
