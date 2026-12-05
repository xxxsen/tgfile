# 部署与运行

本文说明服务启动、持久化目录和升级边界。配置字段与完整 JSON 示例见
[配置与权限](07-configuration.md)，构建和本地启动见[本地开发与验证](11-development.md)。

## 1. 准备配置和持久化目录

将配置保存为宿主机的 `./config/config.json`，按实际环境替换 Telegram 凭据、账号密码、
bucket 和 `external_origin`。下面的 Compose 示例使用这些目录：

| 宿主机目录 | 容器目录 | 用途 |
|---|---|---|
| `./config` | `/config` | 配置文件，只读挂载 |
| `./data` | `/data` | SQLite、WebDAV 上传暂存和逻辑备份工作目录 |
| `./cache` | `/cache` | 当前实例独占的 L2 缓存 |

L2 缓存目录必须与原始数据和其他工作目录隔离，多实例使用各自独立的缓存目录。

## 2. Docker Compose

Docker Compose 示例：

```yaml
services:
  tgfile:
    image: xxxsen/tgfile:latest
    container_name: tgfile
    restart: always
    volumes:
      - ./config:/config:ro
      - ./data:/data
      - ./cache:/cache
    expose:
      - "9901"
    command: serve --config=/config/config.json
```

`expose` 供同一 Docker 网络内的反向代理访问；宿主机需要直接访问时，应按部署环境配置
`ports`。对外使用 HTTPS，并让反向代理的请求体上限和读写超时覆盖上传及导入归档上限。

启动前检查配置，再启动服务：

```bash
docker compose run --rm tgfile check-config --config=/config/config.json
docker compose up -d
```

## 3. 直接运行二进制

构建得到 `tgfile` 后，指定配置文件启动：

```bash
./tgfile check-config --config=/config/config.json
./tgfile serve --config=/config/config.json
```

`check-config` 只解析和校验配置，不初始化日志、SQLite、Telegram、缓存或 HTTP。

## 4. 数据库与缓存升级边界

首次启动和升级启动都会根据嵌入式 `migrations/NNNN_name.sql` 更新 SQLite。无法识别的
旧 schema、migration checksum 变化或 schema 漂移会安全失败，不会重建业务数据。

原地恢复 SQLite、但保留同一 OS 文件身份时，运维必须先停止服务并清空该实例的专用缓存目录。
缓存文件缺失、损坏、超限或本地写入失败会自动失效并回源，不会修改 SQLite、
localfile/Telegram 原始内容或删除 outbox。

从旧版 L2 升级会发生一次冷缓存。升级共享旧 cache volume 时必须先停止旧实例，再启动
新实例；新版本只接管 `v2/` 格式，并只清理由严格目录和文件名规则识别出的旧缓存文件。
L2 缓存回滚不需要数据库迁移；应在所有实例停止后再清空专用 cache volume，避免新旧进程同时
管理缓存文件。

SQLite migration 和历史数据兼容性约束见[数据与存储模型](02-data-and-storage-model.md)。
