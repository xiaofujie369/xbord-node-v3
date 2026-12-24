#!/usr/bin/env bash
# Random Hysteria2 port hopping interval for Xboard panels (run on the PANEL server).
# Installs a small Xboard plugin; no core file is modified.
#
#   xboard-hop-random.sh [install] [--min 100] [--max 150] [--dir PATH | --container NAME]
#   xboard-hop-random.sh uninstall [--dir PATH | --container NAME]
set -Eeuo pipefail
umask 022

say() { printf '==> %s\n' "$*"; }
fail() { printf '错误：%s\n' "$*" >&2; exit 1; }

ACTION=install MIN=100 MAX=150 DIR='' CONTAINER=''
while (($#)); do
    case $1 in
    install | uninstall) ACTION=$1; shift ;;
    --min) MIN=${2:-}; shift 2 || fail '--min 缺少数值' ;;
    --max) MAX=${2:-}; shift 2 || fail '--max 缺少数值' ;;
    --dir) DIR=${2:-}; shift 2 || fail '--dir 缺少路径' ;;
    --container) CONTAINER=${2:-}; shift 2 || fail '--container 缺少名称' ;;
    -h | --help) sed -n '2,7p' "$0"; exit 0 ;;
    *) fail "未知参数 $1" ;;
    esac
done
[[ $EUID == 0 ]] || fail '请用 root 执行'
[[ $MIN =~ ^[0-9]{1,5}$ && $MAX =~ ^[0-9]{1,5}$ ]] || fail '间隔必须是整数秒'
MIN=$((10#$MIN)) MAX=$((10#$MAX))
((MIN >= 5 && MIN <= MAX && MAX <= 86400)) || fail '间隔需满足 5 <= 最小值 <= 最大值 <= 86400'

is_xboard_dir() { [[ -f $1/artisan && -f $1/app/Services/Plugin/PluginManager.php ]]; }

# Find exactly one panel: Docker containers first, then source installs.
if [[ -z $DIR && -z $CONTAINER ]]; then
    containers=() dirs=()
    if command -v docker >/dev/null; then
        while read -r c; do
            docker exec "$c" test -f /www/app/Services/Plugin/PluginManager.php 2>/dev/null </dev/null && containers+=("$c")
        done < <(docker ps --format '{{.Names}}' 2>/dev/null)
    fi
    for d in "$PWD" /www/wwwroot/* /var/www/* /opt/* /root/*; do
        # A compose folder without vendor/ is not a source install.
        is_xboard_dir "$d" && [[ -d $d/vendor ]] && dirs+=("$(readlink -f "$d")")
    done
    if ((${#dirs[@]})); then mapfile -t dirs < <(printf '%s\n' "${dirs[@]}" | sort -u); fi
    if ((${#containers[@]} + ${#dirs[@]} > 1)); then
        printf '找到多个 Xboard，请指定其中一个：\n' >&2
        ((${#containers[@]})) && printf '  --container %s\n' "${containers[@]}" >&2
        ((${#dirs[@]})) && printf '  --dir %s\n' "${dirs[@]}" >&2
        exit 1
    fi
    ((${#containers[@]} + ${#dirs[@]} == 1)) || fail '没有找到 Xboard。请在面板服务器上执行，或用 --dir 指定面板目录（含 artisan 文件）'
    CONTAINER=${containers[0]:-} DIR=${dirs[0]:-}
fi

if [[ -n $CONTAINER ]]; then
    say "面板：Docker 容器 $CONTAINER"
    ROOT=/www
    docker exec "$CONTAINER" test -f /www/app/Services/Plugin/PluginManager.php || fail "容器 $CONTAINER 里没有支持插件的 Xboard"
    in_panel() { docker exec -i -w /www "$CONTAINER" "$@"; }
    PHP=php
else
    DIR=$(readlink -f "$DIR") && is_xboard_dir "$DIR" || fail "$DIR 不是支持插件的 Xboard 目录"
    say "面板：$DIR"
    ROOT=$DIR
    # aaPanel keeps PHP outside PATH, and the default php may be too old for the panel.
    PHP=''
    for p in $(ls -1d /www/server/php/8[2-9]/bin/php 2>/dev/null | sort -r) php; do
        command -v "$p" >/dev/null && (cd "$DIR" && "$p" artisan --version >/dev/null 2>&1) && { PHP=$p; break; }
    done
    [[ -n $PHP ]] || fail '没有找到能运行面板的 PHP（需要 8.2 或更高）'
    OWNER=$(stat -c %U "$DIR/artisan")
    # Run as the site owner so that no root-owned cache or log files are left behind.
    in_panel() { (cd "$DIR" && if [[ $OWNER == root || $OWNER == UNKNOWN ]]; then "$@"; else runuser -u "$OWNER" -- "$@"; fi); }
fi
in_panel grep -q 'client.subscribe.servers' app/Http/Controllers/V1/Client/ClientController.php </dev/null ||
    fail '面板版本太旧，缺少订阅挂钩，请先升级 Xboard'

PLUGIN=$ROOT/plugins/HopRandom
as_root() { if [[ -n $CONTAINER ]]; then docker exec -i -u 0 "$CONTAINER" "$@"; else "$@"; fi; }

manage() {
    in_panel "$PHP" -- "$@" <<'PHP'
<?php
require 'vendor/autoload.php';
$app = require 'bootstrap/app.php';
$app->make(Illuminate\Contracts\Console\Kernel::class)->bootstrap();
$manager = app(App\Services\Plugin\PluginManager::class);
$row = fn () => App\Models\Plugin::where('code', 'hop_random');
try {
    if ($argv[1] === 'uninstall') {
        if ($row()->exists()) {
            $manager->uninstall('hop_random');
        }
    } else {
        if (!$row()->exists()) {
            $manager->install('hop_random');
        }
        $version = json_decode(file_get_contents('plugins/HopRandom/config.json'), true)['version'];
        $row()->update(['config' => json_encode(['min' => (int) $argv[2], 'max' => (int) $argv[3]]), 'version' => $version]);
        $manager->enable('hop_random');
    }
    echo "PLUGIN_OK\n";
} catch (Throwable $e) {
    echo $e->getMessage(), "\n";
    exit(1);
}
PHP
}

reload_panel() {
    # Octane keeps old code in memory; PHP-FPM picks changes up by itself.
    if [[ -n $CONTAINER ]]; then
        in_panel "$PHP" artisan octane:reload </dev/null >/dev/null 2>&1 || true
        return
    fi
    # Octane may run as root while the site owner is www, so signal its master directly
    # (this is what octane:reload does) instead of running artisan as root.
    local state=$DIR/storage/logs/octane-server-state.json pid
    [[ -f $state ]] || return 0
    pid=$(grep -oE '"masterProcessId": *[0-9]+' "$state" | grep -oE '[0-9]+$') || return 0
    if tr '\0' ' ' <"/proc/$pid/cmdline" 2>/dev/null | grep -qiE 'swoole|octane'; then kill -USR1 "$pid" || true; fi
}

if [[ $ACTION == uninstall ]]; then
    out=$(manage uninstall) && [[ $out == *PLUGIN_OK* ]] || fail "卸载失败：$out"
    as_root rm -rf "$PLUGIN" </dev/null
    reload_panel
    say '已卸载，订阅恢复为面板里填写的固定间隔'
    exit 0
fi

as_root mkdir -p "$PLUGIN" </dev/null
as_root tee "$PLUGIN/config.json" >/dev/null <<'JSON'
{
    "name": "HY2 随机端口跳跃 Hop Random",
    "code": "hop_random",
    "version": "1.0.0",
    "type": "feature",
    "description": "给使用端口范围的 Hysteria2 节点下发随机跳跃间隔。mihomo 1.19.24 及以上每次换端口都随机，其他客户端每次更新订阅时随机一次。",
    "author": "xiaofujie369",
    "require": { "xboard": ">=1.0.0" },
    "config": {
        "min": { "type": "number", "default": 100, "label": "最小间隔（秒）", "description": "不小于 5" },
        "max": { "type": "number", "default": 150, "label": "最大间隔（秒）", "description": "不小于最小间隔" }
    }
}
JSON
as_root tee "$PLUGIN/Plugin.php" >/dev/null <<'PHP'
<?php

namespace Plugin\HopRandom;

use App\Services\Plugin\AbstractPlugin;
use Illuminate\Foundation\Http\Events\RequestHandled;
use Illuminate\Http\Request;

class Plugin extends AbstractPlugin
{
    private const RANGE = 'hop_random.range';

    /** Dispatchers that already have the listener; Octane boots plugins on every request. */
    private static ?\WeakMap $hooked = null;

    public function boot(): void
    {
        $min = max(5, (int) $this->getConfig('min', 100));
        $max = max($min, (int) $this->getConfig('max', 150));

        $this->filter('client.subscribe.servers', function ($servers, $user = null, $request = null) use ($min, $max) {
            foreach ($servers as $i => $server) {
                if (($server['type'] ?? null) === 'hysteria' && !empty($server['ports'])
                    && (int) data_get($server, 'protocol_settings.version') === 2) {
                    data_set($servers, "$i.protocol_settings.hop_interval", random_int($min, $max));
                }
            }
            if ($request instanceof Request && $max > $min && self::supportsRange($request)) {
                $request->attributes->set(self::RANGE, "$min-$max");
            }
            return $servers;
        });

        self::$hooked ??= new \WeakMap();
        $events = app('events');
        if (!isset(self::$hooked[$events])) {
            self::$hooked[$events] = true;
            // A closure: the container cannot instantiate plugin classes for [class, method] listeners.
            $events->listen(RequestHandled::class, static fn (RequestHandled $event) => self::writeRange($event));
        }
    }

    /** The panel casts the interval to an integer, so the range is written into the finished YAML. */
    private static function writeRange(RequestHandled $event): void
    {
        $range = $event->request->attributes->get(self::RANGE);
        $body = $range ? $event->response->getContent() : null;
        if (is_string($body) && str_contains($body, 'hop-interval:')) {
            $event->response->setContent(
                preg_replace('/(\bhop-interval:\s*)[\'"]?\d+(?:-\d+)?[\'"]?/', '${1}' . $range, $body) ?? $body
            );
        }
    }

    /** mihomo reads "min-max" since 1.19.24; older cores reject the whole profile. */
    private static function supportsRange(Request $request): bool
    {
        $agent = (string) ($request->input('flag') ?: $request->userAgent());
        return preg_match('~(?:clash\.meta|mihomo)[/ ]v?(\d+\.\d+\.\d+)~i', $agent, $m) === 1
            && version_compare($m[1], '1.19.24', '>=');
    }
}
PHP
as_root chown -R --reference="$ROOT/artisan" "$PLUGIN" </dev/null 2>/dev/null ||
    as_root chown -R "$(as_root stat -c '%u:%g' "$ROOT/artisan" </dev/null)" "$PLUGIN" </dev/null

out=$(manage install "$MIN" "$MAX") && [[ $out == *PLUGIN_OK* ]] || fail "插件启用失败：$out"
reload_panel
say "安装完成：Hysteria2 端口跳跃间隔 ${MIN}-${MAX} 秒随机"
say '只对「连接端口」填了范围（例如 35000-39000）的 Hysteria2 节点生效；用户更新订阅后开始使用'
say '以后可在面板后台「插件管理」里修改秒数或停用'
if [[ -n $CONTAINER ]] && ! docker inspect -f '{{range .Mounts}}{{println .Destination}}{{end}}' "$CONTAINER" | grep -qx /www/plugins; then
    say '提示：容器没有挂载 /www/plugins，重建容器后需要重新执行本脚本'
fi
