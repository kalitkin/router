#!/bin/bash
###############################################################################
# deploy-cdn.sh — синхронизирует CDN (cdn.self-music.ru) с main (self-music.online)
#
# Нужно, потому что CI/deploy.sh обновляет только self-music.online, а
# cdn.self-music.ru — отдельный статический сервер. Раньше на CDN лежал
# generic vpn-connect.sh и старый vpnd, из-за чего Keenetic-установщик
# (CDN-first) ставил не тот скрипт и старый бинарь.
#
# Запуск на сервере self-music.online (если есть SSH/rsync до CDN):
#   cd /root/router && git pull && bash files/deploy-cdn.sh
# Или локально, если доступ к CDN:
#   bash files/deploy-cdn.sh
#
# Переменные (по умолчанию):
#   CDN_HOST=cdn.self-music.ru  CDN_PORT=22  CDN_USER=root
#   CDN_KEY=$HOME/.ssh/id_ed25519
#
# Проверяет sha256 после копирования и падает, если не совпало.
###############################################################################

set -euo pipefail

WEB="${WEB:-/var/www/self-music.online}"
CDN_HOST="${CDN_HOST:-cdn.self-music.ru}"
CDN_PORT="${CDN_PORT:-22}"
CDN_USER="${CDN_USER:-root}"
CDN_KEY="${CDN_KEY:-$HOME/.ssh/id_ed25519}"
RSYNC_BIN="${RSYNC_BIN:-rsync}"

echo "=== deploy-cdn: $WEB -> $CDN_USER@$CDN_HOST:$CDN_PORT ==="

command -v "$RSYNC_BIN" >/dev/null || { echo "ERROR: rsync не найден"; exit 1; }

RSYNC_OPTS=(-av --chmod=D755,F755
  -e "ssh -i $CDN_KEY -p $CDN_PORT -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15")

sync_file() {
    local src="$1" dst="$2"
    [ -f "$src" ] || { echo "  WARN: нет $src — пропускаю"; return; }
    "$RSYNC_BIN" "${RSYNC_OPTS[@]}" "$src" "$CDN_USER@$CDN_HOST:$dst"
    echo "  ✓ $dst"
}

# Скрипты Keenetic: main/router/keenetic -> CDN/packages/scripts
sync_file "$WEB/router/keenetic-install.sh" "/packages/keenetic-install.sh"
sync_file "$WEB/router/keenetic/vpn-connect.sh" "/packages/scripts/vpn-connect.sh"
sync_file "$WEB/router/keenetic/S99vpnd" "/packages/scripts/S99vpnd"
sync_file "$WEB/router/keenetic/sing-box-init" "/packages/scripts/sing-box-init"

# vpnd + sing-box + sha256 по архитектурам (те, что ставит installer)
for arch in mipsle-softfloat mipsel_24kc mips_24kc mips_74kc x86_64 armv7 aarch64_cortex-a53; do
    sync_file "$WEB/packages/latest/$arch/vpnd" "/packages/latest/$arch/vpnd"
    sync_file "$WEB/packages/latest/$arch/vpnd.sha256" "/packages/latest/$arch/vpnd.sha256"
    sync_file "$WEB/packages/latest/$arch/sing-box.tar.gz" "/packages/latest/$arch/sing-box.tar.gz"
done

echo
echo "=== Проверка sha256 на CDN ==="
check_remote() {
    local remote="$1" local_file="$2"
    local want got
    want=$(sha256sum "$local_file" | awk '{print $1}')
    got=$(ssh -i "$CDN_KEY" -p "$CDN_PORT" -o StrictHostKeyChecking=accept-new \
          -o ConnectTimeout=15 "$CDN_USER@$CDN_HOST" "sha256sum '$remote' | awk '{print \$1}'" 2>/dev/null) || {
        echo "  !! не удалось проверить $remote"; return 1; }
    if [ "$want" = "$got" ]; then
        echo "  OK  $remote"
    else
        echo "  FAIL $remote  want=$want got=$got"
        return 1
    fi
}

rc=0
check_remote "/packages/scripts/vpn-connect.sh" "$WEB/router/keenetic/vpn-connect.sh" || rc=1
check_remote "/packages/scripts/S99vpnd" "$WEB/router/keenetic/S99vpnd" || rc=1
check_remote "/packages/scripts/sing-box-init" "$WEB/router/keenetic/sing-box-init" || rc=1
check_remote "/packages/latest/mipsle-softfloat/vpnd" "$WEB/packages/latest/mipsle-softfloat/vpnd" || rc=1
check_remote "/packages/latest/mipsle-softfloat/vpnd.sha256" "$WEB/packages/latest/mipsle-softfloat/vpnd.sha256" || rc=1

if [ "$rc" -ne 0 ]; then
    echo "ERROR: CDN не совпал с main. Проверь доступ/пути/права."
    exit 1
fi

echo "=== CDN синхронизирован с main ==="