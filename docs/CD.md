# Precinct Gatehouse 持续交付（CD）指南

> 本文档说明 `precinct-gatehouse` 如何从 GitHub 仓库自动构建 `linux/amd64` 静态二进制、同步到国内私有镜像仓库（阿里云 ACR / 腾讯云 CCR 个人版），并在目标内网服务器上安全、可回滚地发布上线。

**目录**：[1. 整体架构](#1-整体架构) · [2. 开通国内私有镜像](#2-开通国内免费私有镜像约-3-分钟) · [3. 一次性配置凭据](#3-一次性填入凭据) · [4. 日常发版流程](#4-日常发版流程) · [5. 上线与回滚](#5-目标服务器上线与回滚) · [6. 定时自动拉取](#6-可选开启定时自动拉取) · [7. 安全与回滚保障](#7-安全与回滚保障机制) · [8. 内置自动更新](#8-网关内置自动更新推荐替代外部-timer)

---

## 1. 整体架构

```text
打版本 Tag（如 v0.1.0）或 GitHub 网页手动触发 Run workflow
  │
  ▼
[GitHub Actions: .github/workflows/release.yml]
  ├─ 1. 质量门禁：gofmt / go vet / 全量 go test -count=1 ./...
  ├─ 2. 编译静态 linux/amd64 二进制（注入 -X main.version=<ver>）
  ├─ 3. 生成 SHA256SUMS + RELEASE_META + .tar.gz
  ├─ 4. 发布 GitHub Release（仅 Tag 触发：先传草稿，核对哈希后发布）
  └─ 5. 打包纯制品镜像（deploy/Dockerfile.artifact）推送到国内 ACR / CCR 私有仓库
          │
          ▼（目标服务器直连国内镜像，无需修改 /etc/resolv.conf，不依赖 dockerd DNS）
[目标服务器: /opt/gatehouse/]
  ├─ pull-from-registry.py : 纯 Python 3.7 拉取 OCI 镜像层，内置公共 DNS 兜底解析
  ├─ apply-release.sh      : gatehouse config check 预检 -> 原子替换 bin/gatehouse 软链
  └─ 重启 gatehouse.service -> /healthz 与 /admin/ 健康检查 -> 失败自动秒级回滚
```

> **核心设计原则**
> - Gatehouse 仍以 `systemd` 原生进程运行，不使用 Docker 容器托管网关（仅把国内 ACR/CCR 当作免费的私有“制品中转柜”）。
> - 发布过程**只替换** `bin/gatehouse` 软链指向的二进制文件，**绝不覆盖**线上 `config.yaml` 与 `data/` 目录。

---

## 2. 开通国内免费私有镜像（约 3 分钟）

阿里云容器镜像服务（ACR）个人版或腾讯云容器镜像服务（CCR）个人版均**免费**且支持私有仓库（二选一即可）：

### 方案 A：阿里云 ACR 个人版（推荐）

1. 登录阿里云控制台，搜索并进入 **容器镜像服务 ACR**。
2. 开通 **个人版实例**（免费），如提示设置固定登录密码，请牢记该密码（后续作为 `CN_REGISTRY_PASSWORD`）。
3. 选择地域（如华东 1 杭州），创建一个**命名空间**（如 `<namespace>`）。
4. 在该命名空间下创建仓库 `gatehouse`，仓库类型选 **私有**。
5. 记下公网地址，例如：`registry.cn-hangzhou.aliyuncs.com/<namespace>/gatehouse`。

### 方案 B：腾讯云 CCR 个人版

1. 登录腾讯云控制台，搜索进入 **容器镜像服务 TCR -> 个人版**（免费）。
2. 初始化访问凭证（设置固定登录密码）。
3. 创建**命名空间**与**私有**镜像仓库 `gatehouse`。
4. 记下公网地址，例如：`ccr.ccs.tencentyun.com/<namespace>/gatehouse`。

---

## 3. 一次性填入凭据

开通后，分别把凭据填入 **GitHub 仓库 Secrets** 和 **目标服务器的 `mirror.env`**（只需配置一次，后续发版自动复用）：

### 3.1 配置 GitHub Actions Secrets

进入仓库页面：`Settings -> Secrets and variables -> Actions -> New repository secret`，新增以下 3 个 Secret：

| Secret 名称 | 示例值 | 说明 |
| --- | --- | --- |
| `CN_REGISTRY_IMAGE` | `registry.cn-hangzhou.aliyuncs.com/<namespace>/gatehouse` | 镜像地址（**不要带 `:tag`**） |
| `CN_REGISTRY_USERNAME` | 云厂商镜像登录用户名 | 通常为账号名或个人版分配用户名 |
| `CN_REGISTRY_PASSWORD` | 固定镜像访问密码 | 不要与云账号主密码混淆 |

也可以在已登录 `gh` 的本机直接用命令写入：

```bash
gh secret set CN_REGISTRY_IMAGE --repo <owner>/precinct-gatehouse
gh secret set CN_REGISTRY_USERNAME --repo <owner>/precinct-gatehouse
gh secret set CN_REGISTRY_PASSWORD --repo <owner>/precinct-gatehouse
```

### 3.2 配置目标服务器上的 `mirror.env`

登录目标服务器，进入部署目录并填入相同的 3 项：

```bash
cd /opt/gatehouse
cp mirror.env.example mirror.env
chmod 600 mirror.env
vi mirror.env
```

配置完成后，可在本地执行一次镜像检查与演练（不会重启线上网关）：

```bash
./deploy/scripts/<deploy-script>.sh check-mirror
./deploy/scripts/<deploy-script>.sh dry-run-mirror
```

---

## 4. 日常发版流程

### 方式一：改 VERSION 合并即发版（推荐）

版本号记在仓库根目录的 `VERSION`（不带 `v`，如 `0.2.19`；带 `-` 的如 `0.2.19-rc.3` 发成预发布）。在 PR 里改它，合并到 `main` 后 `release.yml` 自动跑：`v<VERSION>` 还没有 tag 就在合并提交上打 tag 并接着发布；已有 tag 就什么都不做。

也可以手动打 tag，tag 必须打在 `main` 上已合并的提交且与 `VERSION` 一致，否则 workflow 直接失败：

```bash
git fetch origin
git tag v0.1.0 origin/main
git push origin v0.1.0
```

GitHub Actions 会自动执行：

1. 运行 `gofmt`、`go vet` 和全量 `go test`；
2. 构建注入 `version=v0.1.0` 的 `linux/amd64` 二进制；
3. 把产物传进草稿 Release `v0.1.0`，逐个核对 SHA-256 后发布；
4. 推送国内镜像 `:v0.1.0`（若版本号不含 `-`，还会同步更新 `:latest`）。

> **提示**：预发布版本（如 `v0.1.0-rc1`）会标记为 GitHub Pre-release，且**不会**覆盖 `:latest`。

### 方式二：GitHub 网页手动触发构建（测试用，不发 Release）

打开 GitHub 仓库的 **Actions -> release -> Run workflow**，只构建产物并按需推送镜像，不创建 GitHub Release：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `version` | 空 | 可选填写版本号（留空则生成 `manual-<short_sha>`） |
| `push_mirror` | `true` | 是否推送到国内镜像仓库 |
| `update_latest` | `false` | 是否同步更新国内镜像 `:latest` |

---

## 5. 目标服务器上线与回滚

在本地仓库目录执行统一部署脚本 `./deploy/scripts/<deploy-script>.sh`：

| 场景 | 命令 | 说明 |
| --- | --- | --- |
| 从国内镜像拉取并部署最新版本 | `./deploy/scripts/<deploy-script>.sh pull` | 默认拉取 `:latest`（也可指定具体版本如 `pull v0.1.0`） |
| 只检查镜像是否有更新 | `./deploy/scripts/<deploy-script>.sh check-mirror` | 对比远端 Digest 与目标服务器当前 Digest |
| 演练拉取与配置预检 | `./deploy/scripts/<deploy-script>.sh dry-run-mirror` | 下载校验并执行 `config check`，**不重启**服务 |
| 兜底：从 GitHub Release 直推 | `./deploy/scripts/<deploy-script>.sh release v0.1.0` | 本地拉取并校验 Release 后经 SSH 推上服务器 |
| 应急：本机交叉编译当前代码直推 | `./deploy/scripts/<deploy-script>.sh local` | 用于紧急热修复验证 |
| 一键回滚到上一版本 | `./deploy/scripts/<deploy-script>.sh rollback` | 或指定历史版本 `rollback v0.1.0` |
| 查看线上状态与已安装版本 | `./deploy/scripts/<deploy-script>.sh status` / `list` | 查看软链、进程 PID、`/healthz` 与 `/admin/` 状态 |
| 同步最新部署脚本到服务器 | `./deploy/scripts/<deploy-script>.sh sync-scripts` | 更新服务器上的 `scripts/` 与 `mirror.env.example` |

也可以直接在目标服务器本机执行：

```bash
/opt/gatehouse/scripts/pull-and-deploy.sh v0.1.0
```

---

## 6. 可选：开启定时自动拉取

默认情况下，目标服务器**不会**自动拉取更新，需要手动执行部署命令才升级。如果希望服务器每 2 分钟自动检查国内镜像 `:latest` 的 Digest（仅在发生变更时静默滚动升级，无变更不下载也不重启），可执行：

```bash
systemctl enable --now gatehouse-pull.timer
```

查看定时器与日志、或恢复为手动触发：

```bash
# 查看状态与日志
systemctl status gatehouse-pull.timer
journalctl -u gatehouse-pull.service -n 50 --no-pager

# 恢复为手动触发
systemctl disable --now gatehouse-pull.timer
```

---

## 7. 安全与回滚保障机制

1. **绝不覆盖线上配置与数据**：`apply-release.sh` 仅读写 `releases/`、`bin/gatehouse` 软链及 `.current_*` / `.previous_*` 状态标记；`config.yaml`、`data/`、`ROLLBACK.md`、`bin/gatehouse.bak.*` 等历史备份全程保持只读不动。
2. **绝不修改系统 DNS**：目标服务器的 `/etc/resolv.conf` 保持原样；`pull-from-registry.py` 仅在系统 DNS 解析失败时，于进程内部向公共 DNS（如 `223.5.5.5` / `119.29.29.29`）发起直连 UDP 解析。
3. **三道校验防线**：
   - 镜像层下载流式校验 OCI Blob SHA-256；
   - 解压前校验 tar 路径安全性，解压后双校验 `SHA256SUMS` 与 `RELEASE_META`；
   - 切换软链前先用新二进制执行 `gatehouse version` 与 `gatehouse config check --config config.yaml`，任一失败直接中止，不触碰线上进程。
4. **自动秒级回滚**：重启 `gatehouse.service` 后在 25 秒内持续校验 `systemd` 存活状态、`http://127.0.0.1:<listen_port>/healthz` 返回 `status: "ok"`、以及 `http://127.0.0.1:<admin_port>/admin/` 返回正常状态码；若未通过，打印最近 40 行日志并**自动切回上一个版本重新拉起服务**。
5. **并发互斥与基线保护**：使用 `flock` 防止同时触发两次发布；保留最近 5 个版本，且永远不清理当前版本、上一版本及 `baseline-*` 初始基线版本。

---

## 8. 网关内置自动更新（推荐替代外部 timer）

从内置更新器上线起，Gatehouse 自身已原生支持 **OCI 国内镜像** 与 **GitHub Releases** 检查、**Ed25519 验签**、**在途长请求排空后再切版**，以及 `gatehouse supervise` 守护进程在启动失败时**自动回滚**：

1. **生成 Ed25519 发布签名密钥对**（只需一次）：
   ```bash
   gatehouse update keygen
   ```
   - 将输出的 `private_key` 写入 GitHub Secrets：`gh secret set UPDATER_SIGNING_KEY --repo <owner>/precinct-gatehouse`
   - 将输出的 `public_key` 填入管理台 **「系统更新」**（或 `config.yaml` 的 `updater.public_key`），并开启 `require_signature: true`。
   - 签名覆盖范围：发布包内的 `SHA256SUMS` 同时列出 `gatehouse` 与 `RELEASE_META` 的 SHA-256，`SIGNATURE` 是对该 `SHA256SUMS` 的签名，因此版本号也受签名保护。开启 `require_signature: true` 时，GitHub 源会拒绝 `SHA256SUMS` 未列出 `RELEASE_META`（旧签名格式）的发布包，以及 release tag 与已签名 `RELEASE_META.version` 不一致的发布包，以防用旧的合法签名包冒充新版本（降级/重放）。自建发布流程需按 `.github/workflows/release.yml` 先生成 `RELEASE_META`，再生成并签名 `SHA256SUMS`。
2. **在管理台「系统更新」配置自动更新**（全部参数支持热重载）：
   - 选择制品源（国内 OCI 镜像或 GitHub Releases），填好镜像地址/仓库与密码或 Token（加密保存在本地 SQLite `settings` 表，不以明文回传前端）。
   - 开启「启用定时自动检查」与「发现新版后自动排空并升级」。网关拉取新包并完成 `config check` 预检后，会等待活跃流式请求数归零（或达到 `drain_timeout` 上限）再原子切换并重启。
   - **在线升级、版本回滚与 `auto_apply` 必须运行在 `gatehouse supervise` 托管模式下**；直接以 `gatehouse serve` 启动的独立实例仅支持检查更新，控制台和后台会自动拒绝会触发进程退出/重启的在线切换请求（如需命令行升级可运行 `gatehouse update apply` 后手动重启）。
3. **从旧版外部 timer 迁移到内置更新**：
   - 将 `gatehouse.service` 的 `ExecStart` 更新为 `gatehouse supervise --config ...`（参见 `deploy/systemd/` 目录下的服务单元模板）并执行 `systemctl daemon-reload && systemctl restart gatehouse`。
   - 停用旧的外部定时器避免双边拉取冲突：
     ```bash
     systemctl disable --now gatehouse-pull.timer
     ```
4. **常用内置命令行子命令**：
   - `gatehouse update check --config ...`
   - `gatehouse update apply --config ... [--tag v0.1.2] [--force] [--no-restart]`
   - `gatehouse update rollback --config ... [version]`
   - `gatehouse update status --config ...` / `gatehouse update list --config ...`
