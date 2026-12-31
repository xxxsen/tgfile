# 配置与权限

本文说明配置文件、账号权限、各功能开关和缓存约束。部署方式见
[部署与运行](08-deployment.md)，本地隔离环境见[本地开发与验证](11-development.md)。

## 1. 配置示例

下面是包含 Telegram、S3、WebDAV、逻辑备份与管理后台的完整配置示例：

```json
{
  "bind": ":9901",
  "log_info": {
    "console": true,
    "level": "info"
  },
  "db_file": "/data/data.db",
  "bot_kind": "telegram",
  "bot_config": {
    "chatid": 12345,
    "token": "telegram-bot-token",
    "upload_min_interval_ms": 1000
  },
  "user_info": {
    "access-key": "secret-key",
    "admin-viewer": "viewer-password",
    "admin-operator": "operator-password"
  },
  "user_permission": {
    "access-key": [
      "s3:write",
      "webdav:write",
      "backup:write",
      "file:write"
    ],
    "admin-viewer": [
      "admin:read"
    ],
    "admin-operator": [
      "admin:write"
    ]
  },
  "external_origin": [
    "https://files.example.com",
    "https://image.example.com"
  ],
  "s3": {
    "enable": true,
    "buckets": [
      {
        "name": "private-data",
        "acl": "private"
      },
      {
        "name": "public-assets",
        "acl": "public-read"
      }
    ],
    "max_object_size": 5368709120,
    "multipart_expire_hours": 24
  },
  "webdav": {
    "enable": true,
    "root": "/",
    "max_upload_size": 5368709120,
    "upload_temp_dir": "/data/webdav-upload",
    "quota_bytes": 0,
    "max_mutation_entries": 100000,
    "sync_page_size": 1000
  },
  "backup": {
    "enable": false,
    "work_dir": "/data/backup-work",
    "max_archive_bytes": 107374182400,
    "max_expanded_bytes": 1099511627776,
    "max_mapping_count": 100000,
    "max_file_count": 100000,
    "max_part_count": 1000000,
    "max_path_bytes": 1024,
    "artifact_retention_hours": 24,
    "job_retention_days": 30
  },
  "admin": {
    "enable": true,
    "session_idle_minutes": 30,
    "session_max_hours": 12,
    "max_upload_size": 5368709120
  },
  "io_cache": {
    "enable_l1_cache": true,
    "l1_cache_size": 16777216,
    "l1_key_size_limit": 4096,
    "enable_l2_cache": true,
    "l2_cache_size": 5368709120,
    "l2_key_size_limit": 524288,
    "l2_cache_dir": "/cache"
  }
}
```

## 2. 用户与权限

`user_info` 只保存 Basic/S3 access key 与密码；同级 `user_permission` 是唯一授权来源，
两个对象的用户名集合必须完全相同且每个权限数组非空。支持的权限为 `s3:read/write`、
`webdav:read/write`、`backup:read/write`、`admin:read/write`、`file:write`、
`all:read` 和 `all:write`。每个 `*:write` 自动包含同协议的 `*:read`；`all:read`
包含全部读能力，`all:write` 包含全部能力。`file:write` 同时控制 `/file/upload` 与
`/file/purge`。配置解析严格拒绝未知字段、已删除的各功能 `users` 字段和尾随 JSON。

## 3. Telegram 与 S3

bucket ACL：

- `private`：所有 S3 操作都需要认证；
- `public-read`：仅对象 GET/HEAD/GetObjectAttributes 可匿名，List、PUT、Copy 和 Delete
  仍需认证。

同一实例的 Telegram 上传请求串行执行，相邻上传的开始时间至少间隔配置值；删除请求也
串行执行，相邻删除的开始时间至少间隔一秒。因此 `bot_config.upload_min_interval_ms`
不能小于 `1000`。各后端的 `bot_config`、单块上限和本地数据目录由 `blockio.Create`
无副作用构造出的后端实例直接提供，S3 `max_object_size`、WebDAV 与管理后台的
`max_upload_size` 均按当前后端的单块上限乘以单文件最大分片数（100,000）校验。配置不会
兼容旧的单一 `s3.bucket` 字段，bucket 必须显式写入 `s3.buckets` 并指定 ACL。

`s3.multipart_expire_hours` 控制未完成 Multipart Upload 的有效期。缺省或配置为 `0`
时使用 24 小时，显式值只能为 1～24；到期的暂存 part 会进入异步删除状态机。

### 3.1 Google Drive 后端（`bot_kind: "gdrive"`）

支持 `oauth2`（个人 Google / Google One，包括 Google AI Ultra 共享存储池）和
`service_account`（Google Workspace Shared Drive 或域范围委派）两种模式，两者字段互斥，
严格拒绝未知字段：

**OAuth 2.0（个人账号 / 家庭组专用小号，推荐 `drive.file` 最小权限）：**

1. 在 Google Cloud Console 启用 Google Drive API，创建 OAuth 2.0 Desktop Client，并将
   OAuth Consent Screen 切为 `In Production`（`Testing` 模式下 Refresh Token 仅 7 天有效）。
2. 运行内置辅助命令完成 PKCE 授权并生成配置片段：

```bash
./tgfile gdrive auth \
  --client-id="xxxx.apps.googleusercontent.com" \
  --client-secret="GOCSPX-xxxx" \
  --folder-name="tgfile-blocks"
```

也可通过环境变量 `TGFILE_GDRIVE_CLIENT_ID`、`TGFILE_GDRIVE_CLIENT_SECRET` 传入凭据；
远程服务器可通过 SSH 端口转发配合 `--listen=127.0.0.1:8085` 完成回调。

```json
{
  "bot_kind": "gdrive",
  "bot_config": {
    "auth_type": "oauth2",
    "client_id": "xxxx.apps.googleusercontent.com",
    "client_secret": "GOCSPX-xxxx",
    "refresh_token": "1//xxxx",
    "root_folder_name": "tgfile-blocks",
    "block_size": 536870912,
    "chunk_size": 8388608,
    "upload_concurrency": 4,
    "delete_concurrency": 4,
    "delete_batch_size": 20
  }
}
```

**Service Account（Google Workspace Shared Drive / Domain-Wide Delegation）：**

独立 Service Account 默认无个人 Drive 存储空间，必须配合共享云端硬盘（`drive_id` +
`root_folder_name`）或域范围委派（`subject`）使用：

```json
{
  "bot_kind": "gdrive",
  "bot_config": {
    "auth_type": "service_account",
    "service_account_file": "/config/gdrive-sa.json",
    "subject": "",
    "drive_id": "0Axxxxxxxxxx",
    "root_folder_name": "tgfile-blocks",
    "block_size": 536870912
  }
}
```

关键参数约束：

- `root_folder_name`：根目录名称（禁止手动填写 `root_folder_id`）。服务首次启动时自动查找或
  创建该目录并写入警示 `README.md`，同时将解析出的目录 ID 持久化到 SQLite `app_config_tab`；
  后续启动若目录缺失、被移入回收站或目录 ID 与数据库记录不一致会拒绝启动，如需重建数据请先
  删除/重置 SQLite 数据库；
- `block_size`：缺省 `536870912`（512 MiB），范围 `1`～`5 GiB`；
- `chunk_size`：Resumable Upload 分片大小，缺省 `8388608`（8 MiB），须为 `256 KiB` 整数倍且不超过 `256 MiB`；
- `upload_concurrency`（1～32，默认 4）、`delete_concurrency`（1～16，默认 4）、`delete_batch_size`（1～100，默认 20）；
- 上传分块会自动按一级十六进制子目录（`00`～`ff`）分散存放在根目录下，并兼容早期直接平铺在根目录下的分块；请勿手动删除或重命名根目录及其分桶子目录；
- Google 单账号每 24 小时滚动上传上限为 750 GB；使用 `drive.file` 时不要删除对应的 GCP OAuth Client ID。

## 4. WebDAV

WebDAV 使用 `user_info` 中的 Basic Auth 凭据，并由 `webdav:read` / `webdav:write`
决定只读或读写能力。部署在 HTTPS 反向代理后
应在顶层 `external_origin` 数组中列出客户端实际访问的 origin，用于严格校验 COPY/MOVE
的绝对 `Destination`；省略时使用直连请求的 TLS 状态和 Host，服务不会信任任意
`Forwarded` header。未知长度 PUT 会先流式写入
`upload_temp_dir`，完成计数后再进入 Telegram 分片上传；该目录必须位于持久化 volume 并
预留不小于 `max_upload_size` 的空间。`quota_bytes=0` 表示不限制逻辑配额，配额按
WebDAV root 内唯一 File 计费，COPY 同一内容不会重复计费。

完整资源、属性、锁和同步语义见 [WebDAV 协议与资源模型](04-webdav-protocol.md)。

## 5. 逻辑备份

逻辑备份默认关闭。开启时至少一个账号必须具备 `backup:read`：读权限可以创建
导出、查询自己的任务和下载自己的归档；`backup:write` 还可以导入、查看全部任务、取消任务
和读取备份指标。`work_dir` 必须是绝对路径并预留归档空间；服务创建该目录为 `0700`，
其中 artifact、snapshot 和报告为 `0600`。

使用示例见[备份与维护](10-backup-and-maintenance.md)，归档和恢复语义见
[逻辑备份格式与恢复模型](05-logical-backup.md)。

## 6. Web 管理后台

Web 管理后台默认关闭。启用后访问 `https://files.example.com/_admin/`，账号密码来自
`user_info`，`admin:read` 可以浏览、下载、导出及管理自己的导出任务，`admin:write`
还可以上传、条件覆盖、导入及管理全部任务。建议使用不与 S3
Access Key 共用的专用高强度账号。

启用管理后台时，顶层 `external_origin` 数组必须列出浏览器实际访问的 origin；登录和
所有写请求的 `Origin` 必须精确命中其中一项。该数组由管理后台和 WebDAV 共享，列表中的
origin 必须使用同一种 scheme，生产环境只接受 HTTPS，本地 loopback 测试可以使用 HTTP。
Session 只保存在进程内存，服务重启后需要重新登录。
`admin.enable` 与 `backup.enable` 相互独立；只启用管理后台时也会启动持久化导入导出
worker，但不会暴露 `/backup/v2` Basic Auth API。`backup.work_dir` 仍必须位于持久化
volume，并为导入归档和导出 artifact 预留足够空间。反向代理的请求体上限和读写超时必须
覆盖 `admin.max_upload_size` 与 `backup.max_archive_bytes`。

会话、安全边界和接口约定见 [Web 管理后台](06-web-management.md)。

## 7. 文件内容缓存

`io_cache` 的 L1 和 L2 可以分别启用，但文件资格按互斥区间判断，
`*_key_size_limit` 是包含边界的单文件上限：启用 L1 时，大小不超过 L1 上限的文件只写 L1；
其余文件仅在启用 L2 且大小不超过 L2 上限时写 L2。两层同时启用且 L1 上限大于或等于 L2
上限时，L2 没有可服务区间，会自动停用且不创建或锁定 L2 目录。启用某层时，总容量和单文件
上限都必须大于 0，且单文件上限不能超过总容量；禁用层遗留的容量值不参与读取资格判断。

L1 保存进程内不可变字节副本，重启后为空，其总容量同时计入缓存条目的内部管理成本。L2
保存可跨重启恢复的整文件副本，实际磁盘路径位于 `l2_cache_dir/v2/`；L2 容量按 4 KiB
分配单元向上计费，以覆盖小文件即使内容很短仍占用文件系统数据块的事实。除容量上限外，还应
预留一个正在回填的最大文件所需的临时空间。

`l2_cache_dir` 必须是当前实例专用的持久化目录：不能与 SQLite、localfile 后端、
`backup.work_dir` 或 `webdav.upload_temp_dir` 相同、互为祖先或通过已有 symlink 重叠，
也不能由多个 tgfile 进程或容器副本共享。服务会在 `v2/` 取得非阻塞独占锁；锁已被占用时
启动失败。需要多副本部署时，每个副本必须配置独立子目录。

L2 v2 只复用同时匹配当前 SQLite 文件身份、BlockIO 配置、rotate 参数和完整 File 版本身份
的副本。更换数据库文件、后端或凭据会自然冷缓存。
缓存恢复和升级注意事项见[部署与运行](08-deployment.md)，缓存身份、回填和淘汰模型见
[系统架构](01-architecture.md)。

## 8. 启动前校验

启动前可执行无副作用校验；该命令不会初始化日志、SQLite、Telegram、缓存或 HTTP：

```bash
./tgfile check-config --config=/config/config.json
```
