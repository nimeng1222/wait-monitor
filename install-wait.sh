#!/bin/bash

# Color definitions for terminal output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
NC='\033[0m' # No Color

# Logging functions
log_info() {
    echo -e "$1"
}

log_success() {
    echo -e "${GREEN}$1${NC}"
}

log_error() {
    echo -e "${RED}$1${NC}"
}

log_step() {
    echo -e "${YELLOW}$1${NC}"
}


# Global variables
INSTALL_DIR="/opt/wait"
DATA_DIR="/opt/wait"
SERVICE_NAME="wait"
BINARY_PATH="$INSTALL_DIR/wait"
DEFAULT_PORT="25774"
LISTEN_PORT=""
REPO_OWNER="nimeng1222"
REPO_NAME="wait-monitor"
DEFAULT_RELEASE_REPO_URL="https://github.com/nimeng1222/wait-release/releases"
RELEASE_REPO_URL="${WAIT_MAIN_RELEASE_REPO_URL:-$DEFAULT_RELEASE_REPO_URL}"
RELEASE_VERSION="${WAIT_MAIN_RELEASE_VERSION:-}"
SKIP_CHECKSUM_VERIFY="${WAIT_MAIN_SKIP_CHECKSUM:-0}"
SERVICE_USER="wait"
SERVICE_GROUP="wait"
RUNTIME_USER="root"
RUNTIME_GROUP="root"
SERVICE_DATA_DIR="${INSTALL_DIR}/data"

# Show banner
show_banner() {
    clear
    echo "=============================================================="
    echo "            waiting System Installer"
    if [ -n "$RELEASE_VERSION" ]; then
        echo "       ${RELEASE_REPO_URL} (${RELEASE_VERSION})"
    else
        echo "       ${RELEASE_REPO_URL} (latest)"
    fi
    echo "=============================================================="
    echo
}

build_download_url() {
    local file_name="$1"
    if [ -n "$RELEASE_VERSION" ]; then
        echo "${RELEASE_REPO_URL}/download/${RELEASE_VERSION}/${file_name}"
    else
        echo "${RELEASE_REPO_URL}/latest/download/${file_name}"
    fi
}

download_release_asset() {
    local url="$1"
    local output_path="$2"
    curl --proto '=https' --proto-redir '=https' --tlsv1.2 -fL -o "$output_path" "$url"
}

# Check if running as root
check_root() {
    if [ "$EUID" -ne 0 ]; then
        log_error "请使用 root 权限运行此脚本"
        exit 1
    fi
}

# Check for systemd
check_systemd() {
    if ! command -v systemctl >/dev/null 2>&1; then
        return 1
    else
        return 0
    fi
}

# Detect system architecture
detect_arch() {
    local arch=$(uname -m)
    case $arch in
        x86_64)
            echo "amd64"
            ;;
        aarch64)
            echo "arm64"
            ;;
        i386|i686)
            echo "386"
            ;;
        riscv64)
            echo "riscv64"
            ;;
        *)
            log_error "不支持的架构: $arch"
            exit 1
            ;;
    esac
}

# Check if wait is already installed
is_installed() {
    if [ -f "$BINARY_PATH" ]; then
        return 0 # 0 means true in bash exit codes
    else
        return 1 # 1 means false
    fi
}

# Install dependencies
install_dependencies() {
    log_step "检查并安装依赖..."

    if ! command -v curl >/dev/null 2>&1; then
        if command -v apt >/dev/null 2>&1; then
            log_info "使用 apt 安装依赖..."
            apt update
            apt install -y curl
        elif command -v yum >/dev/null 2>&1; then
            log_info "使用 yum 安装依赖..."
            yum install -y curl
        elif command -v apk >/dev/null 2>&1; then
            log_info "使用 apk 安装依赖..."
            apk add curl
        else
            log_error "未找到支持的包管理器 (apt/yum/apk)"
            exit 1
        fi
    fi
}

sha256_file() {
    local file_path="$1"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$file_path" | awk '{print $1}'
        return
    fi
    if command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$file_path" | awk '{print $1}'
        return
    fi
    if command -v openssl >/dev/null 2>&1; then
        openssl dgst -sha256 "$file_path" | awk '{print $NF}'
        return
    fi
    log_error "未找到 sha256 校验工具"
    exit 1
}

download_release_checksums() {
    local checksum_url
    local checksums_path
    checksum_url="$(build_download_url "SHA256SUMS.txt")"
    checksums_path="$(mktemp)"
    if ! download_release_asset "$checksum_url" "$checksums_path"; then
        rm -f "$checksums_path"
        return 1
    fi
    printf '%s\n' "$checksums_path"
}

expected_release_checksum() {
    local checksums_path="$1"
    local file_name="$2"
    awk -v bare="$file_name" -v wait_main_path="wait-main/${file_name}" '$2 == bare || $2 == wait_main_path { print $1; exit }' "$checksums_path"
}

verify_downloaded_release_file() {
    local file_path="$1"
    local file_name="$2"

    if [ "$SKIP_CHECKSUM_VERIFY" = "1" ]; then
        log_info "已通过 WAIT_MAIN_SKIP_CHECKSUM=1 跳过 SHA256 校验"
        return 0
    fi

    local checksums_path
    local expected_hash
    local actual_hash

    if ! checksums_path="$(download_release_checksums)"; then
        log_error "无法下载 SHA256SUMS.txt，拒绝安装未校验二进制。需要时可显式设置 WAIT_MAIN_SKIP_CHECKSUM=1。"
        return 1
    fi
    expected_hash="$(expected_release_checksum "$checksums_path" "$file_name")"
    rm -f "$checksums_path"

    if [ -z "$expected_hash" ]; then
        log_error "SHA256SUMS.txt 中未找到 ${file_name} 的校验值"
        return 1
    fi

    actual_hash="$(sha256_file "$file_path")"
    if [ "$actual_hash" != "$expected_hash" ]; then
        log_error "下载文件校验失败: expected ${expected_hash}, got ${actual_hash}"
        return 1
    fi

    log_success "下载文件 SHA256 校验通过"
}

copy_backup_verified() {
    local source_path="$1"
    local backup_path="$2"

    rm -f "$backup_path"
    cp "$source_path" "$backup_path"
    if [ ! -s "$backup_path" ]; then
        return 1
    fi

    local source_hash
    local backup_hash
    source_hash="$(sha256_file "$source_path")"
    backup_hash="$(sha256_file "$backup_path")"
    if [ "$source_hash" != "$backup_hash" ]; then
        return 1
    fi

    chmod +x "$backup_path"
    printf '%s\n' "$source_hash"
}

restore_backup_verified() {
    local backup_path="$1"
    local destination_path="$2"
    local expected_hash="$3"

    cp "$backup_path" "$destination_path"
    chmod +x "$destination_path"
    if [ -n "$expected_hash" ] && [ "$(sha256_file "$destination_path")" != "$expected_hash" ]; then
        return 1
    fi
}

verify_binary_compatible() {
    local binary_path="$1"
    local verify_output
    local verify_status=0
    local verify_dir
    verify_dir="$(mktemp -d "${INSTALL_DIR}/wait.verify.XXXXXX" 2>/dev/null || mktemp -d)"
    if command -v timeout >/dev/null 2>&1; then
        verify_output="$(cd "$verify_dir" && WAIT_DB_FILE="${verify_dir}/wait.db" timeout 8s "$binary_path" server -l 127.0.0.1:0 2>&1)" || verify_status=$?
    else
        verify_output="$(cd "$verify_dir" && WAIT_DB_FILE="${verify_dir}/wait.db" "$binary_path" server -l 127.0.0.1:0 2>&1 & pid=$!; sleep 8; kill "$pid" >/dev/null 2>&1 || true; wait "$pid" 2>/dev/null || true)"
        verify_status=124
    fi
    rm -rf "$verify_dir"
    if echo "$verify_output" | grep -qi "CGO_ENABLED\|go-sqlite3\|requires cgo\|sqlite3.*cgo"; then
        return 1
    fi
    if [ "$verify_status" -ne 0 ] && [ "$verify_status" -ne 124 ]; then
        return 1
    fi
}

ensure_service_account() {
    if id -u "$SERVICE_USER" >/dev/null 2>&1; then
        return 0
    fi

    if command -v useradd >/dev/null 2>&1; then
        useradd --system --home-dir "$INSTALL_DIR" --shell /usr/sbin/nologin --user-group "$SERVICE_USER" 2>/dev/null \
            || useradd --system --home "$INSTALL_DIR" --shell /bin/false "$SERVICE_USER" 2>/dev/null \
            || true
    elif command -v adduser >/dev/null 2>&1; then
        adduser --system --home "$INSTALL_DIR" --shell /usr/sbin/nologin "$SERVICE_USER" 2>/dev/null \
            || adduser -S -D -H -h "$INSTALL_DIR" "$SERVICE_USER" 2>/dev/null \
            || true
    fi

    id -u "$SERVICE_USER" >/dev/null 2>&1
}

select_runtime_identity() {
    local port="$1"
    RUNTIME_USER="root"
    RUNTIME_GROUP="root"

    if ! ensure_service_account; then
        log_info "无法创建专用服务账号，将继续以 root 运行"
        return
    fi

    if [ "$port" -lt 1024 ] && ! command -v setcap >/dev/null 2>&1; then
        log_info "监听端口低于 1024 且未检测到 setcap，将继续以 root 运行"
        return
    fi

    RUNTIME_USER="$SERVICE_USER"
    RUNTIME_GROUP="$SERVICE_GROUP"
}

prepare_runtime_paths() {
    mkdir -p "$INSTALL_DIR" "$DATA_DIR" "$SERVICE_DATA_DIR"
    if [ "$RUNTIME_USER" != "root" ]; then
        # 运行用户非 root：必须让它对 INSTALL_DIR 有进入权限，
        # 否则 systemd 的 WorkingDirectory 会因 EACCES 直接退出 (status=200/CHDIR)。
        chown "$RUNTIME_USER:$RUNTIME_GROUP" "$INSTALL_DIR"
        chmod 750 "$INSTALL_DIR"
        chown -R "$RUNTIME_USER:$RUNTIME_GROUP" "$SERVICE_DATA_DIR"
        chmod 750 "$SERVICE_DATA_DIR"
    else
        chmod 755 "$INSTALL_DIR"
    fi
}

current_service_file() {
    echo "/etc/systemd/system/${SERVICE_NAME}.service"
}

current_service_user() {
    local service_file
    service_file="$(current_service_file)"
    if [ ! -f "$service_file" ]; then
        echo "root"
        return
    fi
    sed -n 's/^User=//p' "$service_file" | head -n 1
}

current_service_port() {
    local service_file
    service_file="$(current_service_file)"
    if [ ! -f "$service_file" ]; then
        echo "$DEFAULT_PORT"
        return
    fi
    sed -n 's/^ExecStart=.*0\.0\.0\.0:\([0-9][0-9]*\).*$/\1/p' "$service_file" | head -n 1
}

configure_binary_runtime_privileges() {
    local port="$1"
    if command -v setcap >/dev/null 2>&1; then
        setcap -r "$BINARY_PATH" 2>/dev/null || true
    fi

    if [ "$RUNTIME_USER" != "root" ] && [ "$port" -lt 1024 ]; then
        if ! command -v setcap >/dev/null 2>&1; then
            log_error "端口低于 1024 时需要 setcap 支持非 root 绑定"
            return 1
        fi
        setcap cap_net_bind_service=+ep "$BINARY_PATH"
    fi
}


# Binary installation
install_binary() {
    log_step "开始二进制安装..."

    if is_installed; then
        log_info "wait 已安装。要升级，请使用升级选项。"
        return
    fi


    # 监听端口输入，校验范围 1-65535
    while true; do
        read -p "请输入监听端口 [默认: $DEFAULT_PORT]: " input_port
        if [[ -z "$input_port" ]]; then
            LISTEN_PORT="$DEFAULT_PORT"
            break
        elif [[ "$input_port" =~ ^[0-9]+$ ]] && (( input_port >= 1 && input_port <= 65535 )); then
            LISTEN_PORT="$input_port"
            break
        else
            log_error "端口号无效，请输入 1-65535 之间的数字。"
        fi
    done

    install_dependencies

    local arch=$(detect_arch)
    log_info "检测到架构: $arch"

    select_runtime_identity "$LISTEN_PORT"

    log_step "创建安装目录: $INSTALL_DIR"
    mkdir -p "$INSTALL_DIR"

    log_step "创建数据目录: $DATA_DIR"
    mkdir -p "$DATA_DIR"
    prepare_runtime_paths

    local file_name="wait-linux-${arch}"
    local download_url
    download_url="$(build_download_url "$file_name")"

    log_step "下载 wait 二进制文件..."
    log_info "URL: $download_url"

    if ! download_release_asset "$download_url" "$BINARY_PATH"; then
        log_error "下载失败，请确认 release 产物存在且当前安装脚本有权限访问该下载地址"
        return 1
    fi
    if ! verify_downloaded_release_file "$BINARY_PATH" "$file_name"; then
        rm -f "$BINARY_PATH"
        return 1
    fi

    chmod +x "$BINARY_PATH"
    log_success "wait 二进制文件安装完成: $BINARY_PATH"
    log_step "验证二进制兼容性..."
    if ! verify_binary_compatible "$BINARY_PATH"; then
        log_error "二进制文件不兼容：检测到 CGO_ENABLED=0 构建，go-sqlite3 无法工作"
        return 1
    fi
    if ! configure_binary_runtime_privileges "$LISTEN_PORT"; then
        return 1
    fi

    if ! check_systemd; then
        log_step "警告：未检测到 systemd，跳过服务创建。"
        log_step "您可以从命令行手动运行 wait："
        log_step "    $BINARY_PATH server -l 0.0.0.0:$LISTEN_PORT"
        echo
        log_success "安装完成！"
        return
    fi

    create_systemd_service "$LISTEN_PORT"

    systemctl daemon-reload
    systemctl enable ${SERVICE_NAME}.service
    systemctl start ${SERVICE_NAME}.service

    if systemctl is-active --quiet ${SERVICE_NAME}.service; then
        log_success "wait 服务启动成功"
        
        log_step "正在获取初始密码..."
        sleep 5 
        local credential_file="${DATA_DIR}/data/initial-admin-credentials.json"
        local username=$(sed -n 's/.*"username":[[:space:]]*"\([^"]*\)".*/\1/p' "$credential_file" 2>/dev/null | head -n 1)
        local password=$(sed -n 's/.*"password":[[:space:]]*"\([^"]*\)".*/\1/p' "$credential_file" 2>/dev/null | head -n 1)
        if [ -z "$password" ]; then
            log_error "未能读取初始凭据文件，请检查 ${credential_file}"
        fi
        show_access_info "$username" "$password" "$LISTEN_PORT" "$credential_file"
    else
        log_error "wait 服务启动失败"
        log_info "查看日志: journalctl -u ${SERVICE_NAME} -f"
        return 1
    fi
}

# Create systemd service file
create_systemd_service() {
    local port="$1"
    log_step "创建 systemd 服务..."

    local service_file="/etc/systemd/system/${SERVICE_NAME}.service"
    cat > "$service_file" << EOF
[Unit]
Description=wait Service
After=network.target

[Service]
Type=simple
ExecStart=${BINARY_PATH} server -l 0.0.0.0:${port}
WorkingDirectory=${DATA_DIR}
Restart=always
TimeoutStopSec=10s
User=${RUNTIME_USER}
Group=${RUNTIME_GROUP}
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ProtectHome=true
ProtectControlGroups=true
ProtectKernelTunables=true
ProtectKernelModules=true
RestrictSUIDSGID=true
LockPersonality=true
ReadWritePaths=${SERVICE_DATA_DIR}

[Install]
WantedBy=multi-user.target
EOF

    log_success "systemd 服务文件创建完成"
}

# Show access information
show_access_info() {
    local username=$1
    local password=$2
    local port=${3:-$DEFAULT_PORT}
    local credential_file=$4
    echo
    log_success "安装完成！"
    echo
    log_info "访问信息："
    log_info "  URL: http://$(hostname -I | awk '{print $1}'):${port}"
    if [ -n "$password" ]; then
        log_info "初始登录信息（仅显示一次）:"
        log_info "  用户名: ${username:-admin}"
        log_info "  密码: $password"
        if [ -n "$credential_file" ]; then
            log_info "  凭据文件: $credential_file"
        fi
    fi
    echo
    log_info "服务管理命令："
    log_info "  状态:  systemctl status $SERVICE_NAME"
    log_info "  启动:   systemctl start $SERVICE_NAME"
    log_info "  停止:    systemctl stop $SERVICE_NAME"
    log_info "  重启: systemctl restart $SERVICE_NAME"
    log_info "  日志:    journalctl -u $SERVICE_NAME -f"
}

stop_service_quickly() {
    local service_unit="${SERVICE_NAME}.service"
    local timeout_seconds="${WAIT_SERVICE_STOP_TIMEOUT:-10}"

    if ! systemctl is-active --quiet "$service_unit"; then
        log_success "wait 服务未运行"
        return 0
    fi

    log_step "停止 wait 服务..."
    systemctl stop --no-block "$service_unit" >/dev/null 2>&1 || true

    local i
    for ((i = 0; i < timeout_seconds; i++)); do
        if ! systemctl is-active --quiet "$service_unit"; then
            systemctl reset-failed "$service_unit" >/dev/null 2>&1 || true
            log_success "wait 服务已停止"
            return 0
        fi
        sleep 1
    done

    log_info "wait 服务停止超过 ${timeout_seconds}s，强制结束旧进程..."
    systemctl kill -s SIGKILL "$service_unit" >/dev/null 2>&1 || true

    for ((i = 0; i < 5; i++)); do
        if ! systemctl is-active --quiet "$service_unit"; then
            systemctl reset-failed "$service_unit" >/dev/null 2>&1 || true
            log_success "wait 服务已强制停止"
            return 0
        fi
        sleep 1
    done

    log_error "wait 服务未能停止，请手动检查: systemctl status ${service_unit}"
    return 1
}

# Upgrade function
upgrade_wait() {
    log_step "升级 wait..."

    if ! is_installed; then
        log_error "wait 未安装。请先安装它。"
        return 1
    fi

    if ! check_systemd; then
        log_error "未检测到 systemd。无法管理服务。"
        return 1
    fi

    if ! stop_service_quickly; then
        return 1
    fi

    log_step "备份当前二进制文件..."
    local backup_path="${BINARY_PATH}.backup"
    local backup_hash
    backup_hash="$(copy_backup_verified "$BINARY_PATH" "$backup_path")" || {
        log_error "备份当前二进制失败，已中止升级"
        systemctl start ${SERVICE_NAME}.service
        return 1
    }
    local current_port
    local configured_user
    current_port="$(current_service_port)"
    configured_user="$(current_service_user)"
    if [ -z "$current_port" ]; then
        current_port="$DEFAULT_PORT"
    fi
    if [ -n "$configured_user" ] && [ "$configured_user" != "root" ]; then
        ensure_service_account || log_info "未能确认专用服务账号存在，将保留当前服务文件配置"
        RUNTIME_USER="$configured_user"
        RUNTIME_GROUP="$configured_user"
    else
        RUNTIME_USER="root"
        RUNTIME_GROUP="root"
    fi
    prepare_runtime_paths

    local arch=$(detect_arch)
    local file_name="wait-linux-${arch}"
    local download_url
    download_url="$(build_download_url "$file_name")"

    log_step "下载最新版本..."
    if ! download_release_asset "$download_url" "$BINARY_PATH"; then
        log_error "下载失败，正在从备份恢复"
        restore_backup_verified "$backup_path" "$BINARY_PATH" "$backup_hash" || log_error "恢复备份校验失败，请手动检查 ${backup_path}"
        configure_binary_runtime_privileges "$current_port" || true
        systemctl start ${SERVICE_NAME}.service
        return 1
    fi
    if ! verify_downloaded_release_file "$BINARY_PATH" "$file_name"; then
        log_error "新二进制校验失败，恢复备份并终止"
        restore_backup_verified "$backup_path" "$BINARY_PATH" "$backup_hash" || log_error "恢复备份校验失败，请手动检查 ${backup_path}"
        configure_binary_runtime_privileges "$current_port" || true
        systemctl start ${SERVICE_NAME}.service
        return 1
    fi

    chmod +x "$BINARY_PATH"
    log_step "验证新二进制兼容性..."
    if ! verify_binary_compatible "$BINARY_PATH"; then
        log_error "新二进制不兼容，恢复备份并终止"
        restore_backup_verified "$backup_path" "$BINARY_PATH" "$backup_hash" || log_error "恢复备份校验失败，请手动检查 ${backup_path}"
        configure_binary_runtime_privileges "$current_port" || true
        systemctl start ${SERVICE_NAME}.service
        return 1
    fi
    if ! configure_binary_runtime_privileges "$current_port"; then
        log_error "应用运行权限失败，恢复备份并终止"
        restore_backup_verified "$backup_path" "$BINARY_PATH" "$backup_hash" || log_error "恢复备份校验失败，请手动检查 ${backup_path}"
        configure_binary_runtime_privileges "$current_port" || true
        systemctl start ${SERVICE_NAME}.service
        return 1
    fi

    log_step "重启 wait 服务..."
    systemctl start ${SERVICE_NAME}.service

    if systemctl is-active --quiet ${SERVICE_NAME}.service; then
        rm -f "$backup_path"
        log_success "wait 升级成功"
    else
        log_error "服务在升级后未能启动"
        log_info "正在回滚到备份版本..."
        restore_backup_verified "$backup_path" "$BINARY_PATH" "$backup_hash" || log_error "恢复备份校验失败，请手动检查 ${backup_path}"
        configure_binary_runtime_privileges "$current_port" || true
        systemctl start ${SERVICE_NAME}.service || true
        return 1
    fi
}

# Uninstall function
uninstall_wait() {
    log_step "卸载 wait..."

    if ! is_installed; then
        log_info "wait 未安装"
        return 0
    fi

    read -p "这将删除 wait。您确定吗？(Y/n): " confirm
    if [[ $confirm =~ ^[Nn]$ ]]; then
        log_info "卸载已取消"
        return 0
    fi

    if check_systemd; then
        log_step "停止并禁用服务..."
        systemctl stop ${SERVICE_NAME}.service >/dev/null 2>&1
        systemctl disable ${SERVICE_NAME}.service >/dev/null 2>&1
        rm -f "/etc/systemd/system/${SERVICE_NAME}.service"
        systemctl daemon-reload
        log_success "systemd 服务已删除"
    fi

    log_step "删除二进制文件..."
    rm -f "$BINARY_PATH"
    # 尝试在目录为空时删除该目录
    rmdir "$INSTALL_DIR" 2>/dev/null || log_info "数据目录 $INSTALL_DIR 不为空，未删除"
    log_success "wait 二进制文件已删除"

    log_success "wait 卸载完成"
    log_info "数据文件保留在 $DATA_DIR"
}

# Show service status
show_status() {
    if ! is_installed; then
        log_error "wait 未安装"
        return
    fi
    if ! check_systemd; then
        log_error "未检测到 systemd。无法获取服务状态。"
        return
    fi
    log_step "wait 服务状态:"
    systemctl status ${SERVICE_NAME}.service --no-pager -l
}

# Show service logs
show_logs() {
    if ! is_installed; then
        log_error "wait 未安装"
        return
    fi
    if ! check_systemd; then
        log_error "未检测到 systemd。无法获取服务日志。"
        return
    fi
    log_step "查看 wait 服务日志..."
    journalctl -u ${SERVICE_NAME} -f --no-pager
}

# Restart service
restart_service() {
    if ! is_installed; then
        log_error "wait 未安装"
        return
    fi
    if ! check_systemd; then
        log_error "未检测到 systemd。无法重启服务。"
        return
    fi
    log_step "重启 wait 服务..."
    systemctl restart ${SERVICE_NAME}.service
    if systemctl is-active --quiet ${SERVICE_NAME}.service; then
        log_success "服务重启成功"
    else
        log_error "服务重启失败"
    fi
}

# Stop service
stop_service() {
    if ! is_installed; then
        log_error "wait 未安装"
        return
    fi
    if ! check_systemd; then
        log_error "未检测到 systemd。无法停止服务。"
        return
    fi
    log_step "停止 wait 服务..."
    systemctl stop ${SERVICE_NAME}.service
    log_success "服务已停止"
}


# Main menu
main_menu() {
    show_banner
    echo "请选择操作："
    echo "  1) 安装 wait"
    echo "  2) 升级 wait"
    echo "  3) 卸载 wait"
    echo "  4) 查看状态"
    echo "  5) 查看日志"
    echo "  6) 重启服务"
    echo "  7) 停止服务"
    echo "  8) 退出"
    echo

    read -p "输入选项 [1-8]: " choice

    case $choice in
        1) install_binary ;;
        2) upgrade_wait ;;
        3) uninstall_wait ;;
        4) show_status ;;
        5) show_logs ;;
        6) restart_service ;;
        7) stop_service ;;
        8) exit 0 ;;
        *) log_error "无效选项" ;;
    esac
}

# Main execution
check_root
main_menu
