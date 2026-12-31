# S3 客户端使用

本文提供 AWS CLI 和 s3cmd 示例。账号权限和 bucket ACL 见
[配置与权限](07-configuration.md)，API、签名和 checksum 的完整语义见
[核心流程与接口设计](03-core-flows-and-api.md)。

## 1. AWS CLI

服务只支持 path-style endpoint；客户端使用 SigV4，region 可填写任意合法值（如 `us-east-1`、`cn`、`auto` 等，下文示例使用 `us-east-1`）。
下面的命令在仓库根目录执行，endpoint 和凭据应替换为自己的配置。
`partNumber` 和 GetObjectAttributes 示例使用已完成的 Multipart 对象 `multipart.bin`。

`user_info` 的 key/value 分别作为 access key 和 secret key：

```bash
export AWS_ACCESS_KEY_ID=access-key
export AWS_SECRET_ACCESS_KEY=secret-key
export AWS_DEFAULT_REGION=us-east-1

aws --endpoint-url https://your-tgfile.example \
  s3 cp ./README.md s3://private-data/README.md

aws --endpoint-url https://your-tgfile.example \
  s3api head-object --bucket private-data --key README.md

aws --endpoint-url https://your-tgfile.example \
  s3api get-object \
  --bucket private-data \
  --key multipart.bin \
  --part-number 2 \
  multipart.part2.bin

aws --endpoint-url https://your-tgfile.example \
  s3api get-object-attributes \
  --bucket private-data \
  --key multipart.bin \
  --object-attributes ETag Checksum ObjectParts StorageClass ObjectSize \
  --max-parts 1000

aws --endpoint-url https://your-tgfile.example \
  s3api get-object \
  --bucket private-data \
  --key README.md \
  --response-content-disposition 'attachment; filename="README.md"' \
  downloaded-README.md

aws --endpoint-url https://your-tgfile.example \
  s3api copy-object \
  --bucket private-data \
  --copy-source private-data/README.md \
  --key archive/README.md

aws --endpoint-url https://your-tgfile.example \
  s3api delete-object --bucket private-data --key archive/README.md
```

## 2. s3cmd

使用 s3cmd 时必须配置 path-style endpoint。`host_bucket` 不得保留 s3cmd 默认的
`%(bucket)s.s3.amazonaws.com`，否则 bucket 请求会发往 AWS：

```ini
[default]
access_key = access-key
secret_key = secret-key
host_base = your-tgfile.example
host_bucket = your-tgfile.example
bucket_location = us-east-1  # 也可填写 auto、cn 等任意合法 region
use_https = True
signature_v2 = False
check_ssl_certificate = True
check_ssl_hostname = True
acl_public = False
enable_multipart = True
multipart_chunk_size_mb = 15
```

`acl_public = False` 只阻止 s3cmd 探测或设置对象级 ACL，不改变 tgfile 配置的 bucket ACL。
Multipart 默认可用且没有服务端开关；`multipart_chunk_size_mb` 是客户端 S3 part 大小，
每个 S3 part 在 Telegram 后端仍会按 20 MiB 上限继续拆成物理 message。常用命令：

```bash
s3cmd ls s3://private-data/
s3cmd sync ./local-dir/ s3://private-data/backup/
s3cmd sync s3://private-data/backup/ ./restore-dir/
s3cmd del --recursive s3://private-data/backup/
```

不要使用 `s3cmd signurl`：s3cmd 2.4 生成 SigV2 URL，而 tgfile 只支持 SigV4 presigned
query。需要预签名 URL 时使用 AWS SDK、AWS CLI 或其他 SigV4 客户端。

## 3. 能力与兼容边界

支持的 API 清单、认证要求及未实现能力统一见
[核心流程与接口设计](03-core-flows-and-api.md)。

Multipart 最终对象支持 S3/直链/WebDAV 的完整读取、HEAD、Range、Copy 和 Delete。
Multipart additional checksum 支持 CRC32、CRC32C、CRC64NVME、SHA1 和 SHA256。
`partNumber` 使用 Complete 后连续的 final Part 编号，不是可能非连续的原 UploadPart 编号；
一个 S3 Part 仍可能跨多个 Telegram message。public-read bucket 的匿名请求如果携带任一
`response-*` 覆盖参数仍必须认证，因为这些参数属于 SigV4 canonical query。
UploadPartCopy、SSE、对象 ACL、bucket 创建/删除、版本控制、tagging 和 lifecycle
暂不支持。

显式 S3 删除/覆盖或 WebDAV DELETE/COPY/MOVE 覆盖移除内容的最后一个路径引用后，后台
worker 会在 Telegram 时限内尝试删除对应 message。WebDAV 成功响应表示路径变更和删除
任务已持久化，不表示 Telegram 已同步删除。逻辑删除成功仍保留 File、Part 和状态记录
用于审计。
