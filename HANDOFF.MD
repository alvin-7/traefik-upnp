# 维护记录

- Traefik 根据模块末段推导包名。`traefik-upnp` 对应 `traefik_upnp`。只运行 Go 编译无法发现 Yaegi 的 `undefined: traefik_upnp` 错误。
- Provider 需要 `Init`、`Provide`、`Stop`。遗漏 `Stop` 会导致 Traefik 在构造 `plugins.PP` 时启动失败。`Provide` 派生可取消的后台任务，不向配置通道投递路由。
- 测试中 File Provider 会拒绝空的 `routers: {}`。删除最后一个路由时应移除该键并保留有效服务。启动时 API 可能暂未就绪，第一次 404 会在下一轮重试。
- Yaegi 把 `fmt.Printf` 输出放到 DEBUG 级别，`log.Printf` 会显示为 ERR。预览映射时需要临时开 DEBUG。
- 在 Linux arm64 的 Traefik 3.5.4 和 3.8.2 上用隔离模拟网关测试了 HTTP、TCP、UDP、共享入口、丢失恢复、续租、删除。在 Linux amd64 的 Traefik 3.6.10 上验证了本地插件离线启动、重启和真实网关的添加、读回、删除。使用固定设备描述 URL，未实测 SSDP 发现。
- 历史静态转发记录可能过期。生成 HTTPS 规则时不按端口号排除入口。UPnP 查询 714 只表示没有查到对应的动态映射，添加时报 718 需要核对网关限制或端口冲突。不要自动删除其他控制器的规则。
- 版本升级后运行 `go vet ./...`、`go test ./...` 和 `sh tests/integration.sh`。观察实际 Traefik 的 `/api/rawdata` 字段和插件日志，尤其关注路由状态及共享入口。
- `clientIP` 默认自动检测，普通 Docker Bridge 选出的源地址通常属于容器子网。跨子网时跳过本轮以免映射到容器地址。切换 IP 后只迁移当前进程有成功写入记录的映射，重启后以租约到期为后备机制。
- `RECONNECT=1 sh tests/integration.sh` 需要可用的隔离子网 `10.203.197.0/28`。已验证 Traefik 3.5.4 与 3.8.2 在同一进程下从 `.3` 换至 `.4`，三条映射均随之迁移。网关为模拟设备。
