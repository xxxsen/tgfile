# 备份与维护

本文提供逻辑备份、归档校验和只读维护的使用示例。配置与权限见
[配置与权限](07-configuration.md)，归档格式、持久化任务和恢复事务见
[逻辑备份格式与恢复模型](05-logical-backup.md)。

## 1. HTTP 逻辑备份

先启用 `backup.enable` 并配置 `backup:read` / `backup:write` 权限；只启用管理后台时
不会开放 `/backup/v2` API。

归档扩展名为 `.tgfb`，媒体类型为
`application/vnd.tgfile.backup.v2+tar+gzip`。HTTP Import 请求体直接发送归档，并要求
`Content-Length`、`Idempotency-Key` 和 `X-Tgfile-Artifact-SHA256`。例如：

```bash
curl -u access-key:secret-key \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: export-001' \
  -d '{"scope":"/"}' \
  https://your-tgfile.example/backup/v2/exports

curl -u access-key:secret-key \
  -H 'Content-Type: application/vnd.tgfile.backup.v2+tar+gzip' \
  -H 'Idempotency-Key: import-001' \
  -H "X-Tgfile-Artifact-SHA256: $(sha256sum full.tgfb | cut -d' ' -f1)" \
  --data-binary @full.tgfb \
  'https://your-tgfile.example/backup/v2/imports?conflict=fail&dry_run=false'
```

导出返回异步 Job；查询任务、下载归档、取消任务和指标接口见
[逻辑备份格式与恢复模型](05-logical-backup.md)。

## 2. 离线逻辑备份

离线命令复用同一格式和持久化任务引擎：

```bash
./tgfile backup export \
  --config=/config/config.json \
  --scope=/ \
  --output=/backup/full.tgfb

./tgfile backup verify \
  --config=/config/config.json \
  --input=/backup/full.tgfb

./tgfile backup import \
  --config=/config/config.json \
  --input=/backup/full.tgfb \
  --conflict=fail
```

`verify` 不连接数据库或 Telegram。导入前建议先运行 `--dry-run`；`fail` 遇到现有文件即
失败，`replace` 原子覆盖同路径文件并让旧内容进入 durable 删除状态机。完整格式、恢复
事务、权限和限制见 [逻辑备份格式与恢复模型](05-logical-backup.md)。

正式导入前可以先执行：

```bash
./tgfile backup import \
  --config=/config/config.json \
  --input=/backup/full.tgfb \
  --conflict=fail \
  --dry-run
```

Export 和 Import 会初始化 SQLite、配置的 BlockIO 及缓存，并等待 Job 终态；
Import 的 dry-run 用于验证归档和恢复计划，不上传内容或发布路径。

## 3. 只读审计与直链 key 校验

只读审计不会执行 migration 或启动在线依赖：

```bash
./tgfile audit \
  --config=/config/config.json \
  --output=/maintenance/audit.json
```

检查直链 key：

```bash
./tgfile check-key --key='0123456789abcdef-example.txt'
```

审计指标和历史数据兼容边界见[数据与存储模型](02-data-and-storage-model.md)。
