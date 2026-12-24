这份教程从零开始，用 xbord-node-v3 搭一个 **Hysteria2（HY2）+ 端口跳跃** 节点，并接入 Xboard 面板。照着复制命令即可，大约 10 分钟。

示例使用的参数如下，可以按需要替换：

| 项目 | 示例值 |
|---|---|
| 伪装域名（SNI） | `www.apple.com` |
| 用户连接端口 | `35000-39000`（UDP） |
| 节点监听端口 | `35000` |
| 跳跃间隔 | `120` 秒 |
| 混淆、ECH | 关闭 |

## 一、准备工作

- 一台 Debian 12 / 13 或 Ubuntu 22.04 / 24.04 的 VPS，x86_64 架构，有 root 权限，内存至少 512 MB。
- 一个能正常使用的 Xboard 面板，用 `https://` 访问。
- 在 VPS 服务商后台的**安全组 / 防火墙**里放行 **UDP 35000-39000**。没有安全组的服务商可以跳过。

> 不建议把 HY2 节点和网站、邮件等重要业务放在同一个 IP 上。万一 IP 被封，其他业务也会受影响。

## 二、在面板添加服务器

1. 打开面板后台的「服务器管理」，新建一台服务器，名称随意。
2. 记下它的 **服务器 ID** 和 **专用 token**，第三步要用。token 相当于密码，不要发给别人。

## 三、在 VPS 上安装节点程序

用 root 登录 VPS，执行：

```bash
apt-get update && apt-get install -y ca-certificates curl && curl -fL --retry 3 https://raw.githubusercontent.com/xiaofujie369/xbord-node-v3/main/install-custom.sh -o /root/install-xboard-custom.sh && bash /root/install-xboard-custom.sh
```

脚本会依次询问：

| 提示 | 填写内容 |
|---|---|
| 面板根地址 | 例如 `https://panel.example.com`，不要带后台路径 |
| 面板服务器 ID | 第二步记下的 ID |
| 服务器专用 token | 第二步记下的 token，**粘贴后屏幕不显示，属于正常现象** |
| 申请证书的域名 | 本教程用自签证书，**直接按回车跳过** |

看到「服务已安装并启动」就说明装好了。程序是编译好的，下载后会自动核对校验值，VPS 上不需要编译。

## 四、生成伪装证书

HY2 必须有证书。这里生成一张 `www.apple.com` 的自签证书，有效期 3 年：

```bash
mkdir -p /root/hy2-cert && cd /root/hy2-cert && umask 077
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -sha256 -days 1095 \
  -keyout key.pem -out cert.pem -subj "/CN=www.apple.com" \
  -addext "subjectAltName=DNS:www.apple.com" \
  -addext "basicConstraints=critical,CA:FALSE"
```

分别显示证书和私钥，下一步要整段复制（包括 `BEGIN` 和 `END` 两行）：

```bash
cat /root/hy2-cert/cert.pem
```

```bash
cat /root/hy2-cert/key.pem
```

## 五、在面板添加 HY2 节点

进入「节点管理」添加节点，类型选 **Hysteria**，按下表填写：

| 选项 | 填写内容 |
|---|---|
| 节点地址 | VPS 的公网 IP |
| 连接端口 | `35000-39000` |
| 服务端口 | `35000`（只填一个数字，不要填范围） |
| 所属服务器 | 第二步创建的服务器 |
| 权限组 | 允许使用这个节点的权限组 |
| 协议版本 | 2 |
| SNI | `www.apple.com` |
| 允许不安全 | 开启（因为是自签证书） |
| 混淆 | 关闭 |
| ECH | 关闭 |
| 上行 / 下行带宽 | 留空，由客户端自动调速 |
| Hop 间隔 | `120` |
| 证书模式 | `content (Cert Push)` |
| 证书内容 / 私钥内容 | 粘贴第四步的 `cert.pem` / `key.pem` |

保存后，节点程序会自动拉取配置，不用重启。

> **关于跳跃间隔：** 面板里只能填一个固定值，先填 `120` 即可。想要 100 到 150 秒随机，做完第六步后看第七步，一条命令就能装好。

## 六、开启端口转发（关键步骤）

节点程序只监听 `35000` 一个端口。要让 `35000-39000` 全部能连，需要在 VPS 上把整段端口转过来。**只在面板填端口范围、不做这一步，客户端连不上。**

### 方法 1：用脚本（推荐）

```bash
curl -fL --retry 3 https://raw.githubusercontent.com/xiaofujie369/xbord-node-v3/main/scripts/xbnode-v3.sh -o /root/xbnode-v3.sh
bash /root/xbnode-v3.sh port-range 35000-39000 --listen-port 35000
```

脚本会检查这段端口有没有被别的程序占用，然后写入规则并设置开机自动生效。查看和关闭：

```bash
bash /root/xbnode-v3.sh status          # 查看转发状态
bash /root/xbnode-v3.sh port-range off  # 关闭转发
```

### 方法 2：手动写规则

和方法 1 **二选一**，不要同时使用。下面的规则只转发 UDP，放在单独的规则表里，不影响 Docker 和已有的防火墙规则。

```bash
apt-get install -y nftables

cat > /etc/hy2-hop.nft <<'EOF'
table inet hy2hop
delete table inet hy2hop
table inet hy2hop {
  chain prerouting {
    type nat hook prerouting priority dstnat - 5; policy accept;
    udp dport 35000-39000 counter redirect to :35000
  }
}
EOF

cat > /etc/systemd/system/hy2-hop.service <<'EOF'
[Unit]
Description=HY2 port hopping (UDP 35000-39000 to 35000)
After=network-pre.target nftables.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /etc/hy2-hop.nft
ExecStop=/usr/sbin/nft delete table inet hy2hop
[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable --now hy2-hop.service
```

查看是否生效，客户端连接后 `packets` 会增加：

```bash
nft list table inet hy2hop
```

### 系统开了 ufw 的话

```bash
ufw status
ufw allow 35000/udp
```

只需要放行监听端口 `35000`，因为转发发生在 ufw 检查之前。显示 `inactive` 就不用处理。

## 七、可选：跳跃间隔改成 100-150 秒随机

跳跃间隔由面板写进订阅，所以这条命令要在**面板服务器**上执行，不是节点 VPS。用 root 执行：

```bash
curl -fsL --retry 3 https://raw.githubusercontent.com/xiaofujie369/xbord-node-v3/main/scripts/xboard-hop-random.sh -o /root/xboard-hop-random.sh && bash /root/xboard-hop-random.sh
```

脚本会自动找到面板，Docker 部署和宝塔（源码）部署都支持。它只安装一个 Xboard 插件，不修改面板自带的文件。

看到 `安装完成：Hysteria2 端口跳跃间隔 100-150 秒随机` 就可以了。客户端**更新订阅**后生效。

不同客户端的效果：

| 客户端 | 效果 |
| --- | --- |
| mihomo 内核 1.19.24 及以上，并且订阅请求里带有内核版本号 | 每次换端口都在 100-150 秒之间随机 |
| 其他客户端（sing-box、小火箭、旧版 mihomo 等） | 每次更新订阅时随机取一个 100-150 的数，下次更新前不变 |

想改成别的范围，重新执行并带上秒数：

```bash
bash /root/xboard-hop-random.sh --min 60 --max 90
```

也可以在面板后台的「插件管理」里修改秒数或停用。卸载后恢复成节点里填写的固定值：

```bash
bash /root/xboard-hop-random.sh uninstall
```

如果提示找到多个面板，或者没有找到面板，用 `--dir` 指定面板目录，Docker 部署用 `--container` 指定容器名：

```bash
bash /root/xboard-hop-random.sh --dir /www/wwwroot/你的面板目录
```

## 八、检查和测试

```bash
systemctl is-active xboard-node-custom
ss -ulnp | grep 35000
journalctl -u xboard-node-custom -n 30 --no-pager
```

正常情况是：第一条显示 `active`，第二条能看到 `xboard-node`，日志里有 `[hysteria2:35000] started, N users`。

然后在客户端**更新订阅**，选择这个节点打开网页。想确认端口跳跃是否工作，可以边看视频边在 VPS 上抓包，隔一两分钟目的端口会变化：

```bash
apt-get install -y tcpdump
tcpdump -ni any 'udp and dst portrange 35000-39000'
```

## 九、常见问题

| 现象 | 处理方法 |
|---|---|
| 日志一直没有 `started` | 检查节点是否绑定到这台服务器，权限组里是否有可用用户 |
| 日志提示没有证书 | 证书模式要选 `content`，证书和私钥要完整粘贴 |
| 完全连不上 | 检查安全组是否放行 **UDP**（不是 TCP）35000-39000 |
| 有时能连、有时不能 | 多半是没有做第六步，只有正好选中 35000 端口时才能连 |
| 脚本提示端口被占用 | 换一段端口，面板和转发规则要一起改 |
| 执行过 `systemctl restart nftables` 后失效 | 方法 1 执行 `systemctl restart xbnode-port-range`，方法 2 执行 `systemctl restart hy2-hop` |

## 十、升级、回滚和卸载

```bash
bash /root/xbnode-v3.sh upgrade     # 升级，配置不变，失败会自动退回旧版
bash /root/xbnode-v3.sh rollback    # 退回上一个版本
bash /root/xbnode-v3.sh uninstall   # 卸载程序，保留配置
```

`/root/xbnode-v3.sh` 会安装脚本发布时对应的版本，升级前请先按第六步方法 1 的第一条命令重新下载它。用方法 2 手动写的规则，卸载时要自己删除：

```bash
systemctl disable --now hy2-hop.service
rm -f /etc/systemd/system/hy2-hop.service /etc/hy2-hop.nft
systemctl daemon-reload
```

## 十一、几点说明

- **端口跳跃为什么有用：** 公开研究显示，防火墙对 QUIC 的封锁按“客户端 IP + 服务器 IP + 目的端口”生效，持续约 180 秒，换端口就不在封锁范围内。
- **180 秒不是连接时长上限：** 它是触发封锁之后的持续时间，不是“连接超过 180 秒就会断”。
- **它不是万能的：** 如果整个 IP 被封，换端口没有用，只能换 IP。
- **关于自签证书：** 开启“允许不安全”后，部分客户端不会验证证书。面板订阅如果能下发证书指纹（Clash 系的 `fingerprint`），建议启用。

参考资料：[USENIX Security 2025：防火墙对 QUIC 的 SNI 封锁研究](https://gfw.report/publications/usenixsecurity25/en/)

> 仅供学习和技术研究，请遵守所在地的法律法规。
