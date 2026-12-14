# traefik-upnp

Traefik v3 的 UPnP Provider 插件。它定期从本机 `/api/rawdata` 读取已启用的 HTTP、TCP 和 UDP 路由，为指定入口维护 IPv4 端口映射。可与 File、Docker 等 Provider 共存，无需访问 Docker Socket。业务请求仍由 Traefik 处理。

**默认只预览。** 只有显式设置 `dryRun: false` 才会写入网关。映射开放整个入口，共用该端口的所有域名和服务都可能从公网访问。请将管理后台、内部服务和公开服务分配到不同入口。

## 先在隔离环境测试

需要 Docker 和 POSIX shell。脚本运行官方 Traefik 与模拟网关，不发布宿主机端口，不访问真实路由器。预览和完整测试使用回环网络。重连测试使用临时隔离子网 `10.203.197.0/28`，断开 Traefik 容器的网络并重新分配地址。完整测试约 45 秒。

```sh
PREVIEW=1 TRAEFIK_IMAGE=traefik:3.8.2 sh tests/integration.sh
TRAEFIK_IMAGE=traefik:3.8.2 sh tests/integration.sh
RECONNECT=1 TRAEFIK_IMAGE=traefik:3.8.2 sh tests/integration.sh
```

单元测试需要 Go 1.22 或更高版本。最后一行是可选的真实设备只读检查，替换为你的设备描述 URL。它仅查询 TCP 8443 的占用状态。

```sh
go vet ./...
go test ./...
UPNP_TEST_GATEWAY=http://192.168.1.1:5351/rootDesc.xml go test -v -count=1 -run TestGatewayReadOnly
```

## 本地插件配置

将仓库放在 Traefik 工作目录的 `plugins-local/src/github.com/alvin-7/traefik-upnp/` 下。可只读挂载到该新增插件目录。把以下片段合并到静态配置，保留原来的 Provider 和入口，重启 Traefik 使其生效。测试配置见 `tests/traefik.yml`。

```yaml
experimental:
  localPlugins:
    upnp:
      moduleName: github.com/alvin-7/traefik-upnp
providers:
  plugin:
    upnp:
      apiURL: http://127.0.0.1:8080
      gateway: http://192.168.1.1:5351/rootDesc.xml
      clientIP: auto
      instance: nas
      intervalSeconds: 30
      leaseSeconds: 3600
      dryRun: true
      rules:
        - websecure:tcp:443:8443
```

| 参数 | 用法 |
| --- | --- |
| `apiURL` | Traefik 进程可访问的回环 HTTP 地址。插件追加 `/api/rawdata`。只允许 `127.0.0.1`，不跟随重定向。 |
| `gateway` | 指定路由器的 HTTP 设备描述 URL，或填私有 IPv4 以启用 SSDP 发现。使用 Docker Bridge 时优先选 URL。 |
| `clientIP` | 默认 `auto`，可省略。每轮检测通往网关的本机 IPv4，也可以固定填写 NAS 局域网地址。 |
| `instance` | 每个实例使用独立的标识，保持稳定，最多 20 个字母、数字、短横线或下划线。 |
| `rules` | 每条按 `入口名:协议:公网端口:宿主机端口` 填写。示例将公网 TCP 443 转到 NAS 的 8443。若 Docker 发布 `8443:443`，最后一项填 8443。 |
| `intervalSeconds` | 每轮完成后等待的秒数，默认 30。每轮读取一次 API，通常每条规则查询一次映射。 |
| `leaseSeconds` | 默认 3600，范围 60 至 86400，至少是检查间隔的四倍。约在租期过半时续期。 |

如果没有可用的本机 API，可以参考下方回环配置。`insecure` 入口不提供认证，只有在 `traefik` 入口专供本机且未对外发布时使用。已有管理入口时请沿用现有安全策略，为本机单独路由到 `api@internal`。不要在公网入口暴露 API。

```yaml
entryPoints:
  traefik:
    address: 127.0.0.1:8080
api:
  insecure: true
  dashboard: false
```

短暂开启 `log.level: DEBUG`，筛选 `traefik-upnp:` 查看 `would create`、`would renew`、`would delete` 或 `conflict`。核对 NAS 端口、防火墙和访问控制后，再决定是否设置 `dryRun: false`。调试日志可能包含配置详情，检查完恢复原日志级别。

## 批量生成 HTTPS 规则

使用 Docker Bridge 且入口按 `https443`、`https3000` 等方式命名时，可以在 Docker 主机上运行以下命令。工具需要 Python 3、PyYAML 和读取容器端口的权限。

```sh
python3 tools/https_rules.py /path/to/traefik.yml --container traefik
```

工具读取静态 YAML 和 Docker 实际发布的 IPv4 端口，输出 `rules` 片段。入口名称以 `https` 开头的 TCP 端口全部参与生成，包括 443 和 3000。公网端口取入口监听端口，内网端口取宿主机发布端口。缺少绑定或存在多个不同的候选端口时会停止并指出对应入口。

请检查输出后合并到 `providers.plugin.upnp.rules`，保留其他手动规则。工具只输出配置，不修改文件或重启服务。入口名只是命名约定，请确认对应路由已启用 TLS。更改静态入口或 Docker 端口绑定时重新生成并重启 Traefik。已有入口的动态路由变更由插件自动同步，无需检查后端容器状态。没有启用路由的入口暂不申请映射。

## 网络重连

自动模式每轮向操作系统查询访问网关时选用的源地址，检查对应接口的子网。查询不发送 UDP 数据。地址变化时，插件关闭空闲连接并重新读取网关描述。断网期间跳过同步，恢复后自动重试，无需重启 Traefik。网关本身的 IP 仍由 `gateway` 指定。

使用 Host 网络的 NAS 或直接连接路由器所在子网的容器可以自动检测。普通 Docker Bridge 中通常只能看到容器的私有地址。如果地址和网关不在同一子网，插件跳过写入。此时可以设置固定的 NAS `clientIP`，并在路由器上为 NAS 保留 DHCP 地址。

迁移时，插件仅删除当前进程成功创建或续租、且描述和目标仍匹配的旧映射。在同一轮确认端口已释放后，插件向新地址申请映射，期间可能短暂中断。进程重启后没有旧地址记录，或路由器禁止从新地址删除旧映射时，插件等待旧租约到期后重试。此功能处理局域网地址变化，不更新公网 DNS。

## 行为与限制

- 同一入口共享一条规则。HTTP 和 TCP 路由匹配 TCP 规则，UDP 单独匹配。忽略 `@internal` 和非启用状态的路由。新增入口需将其加入静态白名单。
- 映射不存在时创建，网关丢失规则后自动恢复。连续两次有效快照均无匹配路由时才删除。只有描述标识、内网 IP 和端口均匹配才续期或删除。UPnP 查询与写入分两步执行，不能保证多个控制器并发写同一端口时的原子性。
- API 不可用时跳过本轮，长期不可用可能导致租约过期。停止插件、移除静态规则或更改目标后，旧映射等待租约自然到期。仅接受永久映射的网关不受支持。
- 没有公网 IPv4、存在上游 NAT、运营商过滤或宿主机防火墙阻挡时，成功映射也不能保证公网可达。请从独立外部网络验证。

## 版本管理

从 [GitHub 仓库](https://github.com/alvin-7/traefik-upnp) 检出要部署的版本。修改模块路径时，请同步更新 `go.mod`、`.traefik.yml` 和 `tests/traefik.yml`。Traefik 根据仓库名推导 Go 包名，`traefik-upnp` 对应 `traefik_upnp`。升级后请用目标 Traefik 版本运行集成测试。
