# 华为产品文档下载管理器 (HWDocsDownGo)

<p align="center">
  <b>基于 Golang + Vue 3 的华为企业产品文档（HDX / CHM / PDF）全量爬虫与多线程批量下载管理器</b>
</p>

---

## 🌟 核心功能与亮点

- ⚡ **在线全自动深度爬虫 + ICSLite 官方直查**：
  - 支持 **大类 ➔ 产品线 ➔ 型号树 ➔ 细分版本 ➔ 产品文档** 的全链路自动化级联递归爬取；
  - 集成 `/icsliteweb/*` 官方文档包直查接口（支持全量产品名 6h 缓存 + 最长公共子串模糊联想、版本清单、HDX/HWICS 文档包与网元包入库、Office 文档检索与批量下线检测）。
- 🧩 **官方版本比较与升级引擎 (`internal/version`)**：
  - 完整对齐 VRC（含 `&` 叠加态与 `C00` 补齐）、RCL（含客户定制码隔离）、DOT、LibVersion 与 `(GPI)` 隔离规则；
  - 支持 `0/1/V/R/C/L/P/ALL` 级别跨度控制，精准驱动文档“最新版”打标与本地库升级巡检。
- 🌐 **浏览器下载接管与云端离线队列 (`internal/browserdl`)**：
  - 兼容华为官网 `127.0.0.1:51299` WebSocket 协议（10 类 RPC 消息、Origin 与华为下载域白名单、`offeringDir` 防穿越清洗）；
  - 支持 Windows 一键注册/注销 `HWToolICSLite://` 自定义 URL Protocol 与 `--dl-start` 静默拉起模式；
  - 支持一键拉取官网云端“离线下载队列”并入队。
- 🔐 **Uniportal OAuth2 登录与 DPAPI 凭据加密 (`internal/auth`)**：
  - 内嵌 Edge/Chrome 临时登录窗口（自动注入 `windowsprogram` UA 与 `window.external.intoProgram` 桥）完成网页登录后自动捕获 `mtoken`，换取 25 分钟自动续期 SSO Token（`ssouuid` + SSO Cookie 自动注入爬虫与下载器）；也保留手动粘贴 `mtoken` / Base64 回调载荷的回退流程，可用环境变量 `HWDOCS_LOGIN_BROWSER` 指定浏览器路径；
  - Windows 使用 DPAPI（`crypt32.dll`），非 Windows 使用本机派生 AES-256-GCM 加密存储 Cookie、mtoken、代理密码与 mTLS 私钥。
- 🛡️ **网关安全防护兼容与智能熔断**：
  - 针对华为官方网关安全防护（WSF Check），支持在 Web 界面一键配置浏览器 Cookie 凭据；
  - 具备 **自动拦截检测与智能熔断机制**，遇到拦截即刻暂停爬取并输出清晰的排查指引，避免无意义请求。
- 🚀 **增强下载引擎与响应头诊断 (`internal/downloader`)**：
  - 调用官方 `doc/file-info` 接口动态解析 CDN 高速直链，也支持直链任务（HOUP 节点 IO 异常自动回退 `download.huawei.com`）；
  - 100MB 分片 `.info` 原子断点续传、全局令牌桶限速、20 点滑动窗口速率平滑、Windows CPU >70% 自动退避；
  - 回溯最多 6 跳重定向头提取 `ErrCode / ErrDescZh / ErrRedirectUrl / SHA256`，落盘前流式校验 SHA-256；
  - 4 倍磁盘空间预检 + 防 ZipSlip/ZipBomb 安全解压、下载回收站（软删除/恢复/彻底删除）与防公式注入 CSV 导出（UTF-8 BOM）。
- 🧰 **HOUP mTLS 找软件、CMS/PGP 验签与系统代理 (`internal/houp`, `internal/verify`, `internal/proxy`)**：
  - 自动探测 Windows WinHTTP 系统代理，也支持手动/直连切换与连通性测试；
  - 支持签发/续期 HOUP RSA-4096 mTLS 客户端证书并检索软件产品线、版本与文件；
  - 内置华为官方 `Integrity Root CA - G2` 与 RSA/ECC OpenPGP 公钥，支持 `.p7s`（含 CRL 吊销核验）与 `.asc` 分离签名校验。
- 🔍 **本地文档库扫描、收藏订阅、定时巡检与离线阅读 (`internal/scanner`, `internal/schedule`, `internal/reader`)**：
  - 免解压读取 `.hdx`/`.hwics` 内 `profile.xml`，自动建立本地文档库档案并精准匹配入库；
  - 支持文档收藏与后台定时巡检（6h 升级检测、12h 下线巡检、6h 收藏更新、24h SQLite `VACUUM INTO` 热备份保留近 5 份与 CRL 刷新）；
  - 内置有界 LRU 16 句柄离线阅读器（防路径穿越 + CSP 沙箱头）与双版本 TOC 目录 Diff 对比。
- 📊 **Uber Zap 高性能日志架构**：
  - **日志分级**：`debug`（详细过程，默认不输出）/ `info`（生命周期与关键状态）/ `warn`（可恢复异常、降级与安全拒绝）/ `error`（操作失败，文件日志附调用栈）；可通过 `--debug` 或系统设置动态切换；
  - **敏感信息脱敏**：下载直链、代理地址、API 查询串等按脱敏后记录；禁止记录 Cookie / Token / 密码 / 私钥等原始凭据；
  - **彩色控制台输出**：终端日志清晰分级，关键指标与 HTTP 标头一目了然；
  - **日志滚动归档**：自动持久化存储于 `HWDDGoData/logs/`，支持启动转储与滚动清理；
  - **WebSocket 实时推流**：Web 页面控制台实时接收推流日志与任务进度。
- 📦 **纯 Go 驱动，零外部依赖**：
  - 采用纯 Go 实现的 SQLite 驱动（`glebarez/sqlite`），无需安装 GCC，无 CGO 依赖；
  - 支持 Windows / Linux 零 CGO 交叉编译，前端基于 Vue 3 + Tailwind CSS 通过 `embed.FS` 打包为单个可执行文件。

---

## 📁 目录与数据规范

为保证工作区整洁，程序运行时产生的所有业务数据均统一存放在 `HWDDGoData/` 独立数据目录下：

```text
HWDocsDownGo/
├── build/                      # 编译输出目录
│   └── HWDocsDownGo.exe        # 主执行程序
├── HWDDGoData/                 # 运行时数据目录 (已在 .gitignore 中忽略)
│   ├── hwdocs.db               # SQLite 本地数据库 (存储全量分类与文档元数据)
│   ├── Downloads/              # 文档默认下载保存目录
│   └── logs/                   # Zap 滚动日志归档目录
│       └── log.log             # 当前运行日志（启动时旧日志转储为 日期时间.log）
├── cmd/server/                 # 服务启动入口
├── internal/                   # 核心业务模块 (api, auth, browserdl, config, crawler, downloader, houp, logger, proxy, reader, scanner, schedule, store, verify, version)
├── web/                        # 前端 SPA 页面与静态资源
└── build.bat                   # Windows 一键编译批处理脚本
```

---

## 🚀 快速启动

### 方式 1: 使用批处理脚本一键构建 (推荐)

在项目根目录下双击运行 `build.bat`，或在 Windows PowerShell / CMD 中执行：

```cmd
.\build.bat
```

编译完成后，直接运行生成的可执行程序：

```cmd
.\build\HWDocsDownGo.exe
```

启动后，程序会自动在默认浏览器中打开管理页面：**`http://127.0.0.1:8088`**。

### 方式 2: 使用 Go 命令行直接运行

```powershell
go run cmd/server/main.go
```

### 💡 常用启动参数

| 参数名 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `--port` | `8088` | 指定 Web 服务监听端口 |
| `--db` | `./HWDDGoData/hwdocs.db` | 自定义 SQLite 数据库文件路径 |
| `--log` | `./HWDDGoData/logs` | 自定义日志保存目录 |
| `--debug` | `false` | 是否开启详细 Debug 调试日志 |
| `--no-browser` | `false` | 启动后不自动在默认浏览器中打开网页 |
| `--dl-start` | `false` | 静默拉起模式（供浏览器 `HWToolICSLite://` 协议调用；若主端口已有实例则自动退出） |

示例：
```powershell
.\build\HWDocsDownGo.exe --port=9000 --debug
```

---

## 📖 使用指南

### 1. 配置浏览器 Cookie（只需操作一次）
由于华为官方文档列表接口启用了客户端安全环境校验（WSF Check），建议在使用爬虫前配置一次 Cookie：
1. 浏览器打开华为官网任意产品文档页（如：`https://support.huawei.com/enterprise/zh/switches/cloudengine-58-68-78-88-98-pid-252837181`）；
2. 按 `F12` 打开开发者工具，在 **网络 (Network)** 中复制任意发往 `support.huawei.com` 请求头中的 **`Cookie:`** 值；
3. 打开本系统左侧 **【系统设置】**，粘贴到 **“自定义 Cookie”** 输入框中并保存。

### 2. 爬取产品文档
- **全量深度爬取**：进入 **【爬虫中心】**，点击 **【一键全量深度爬取】**，系统将自动抓取全部大类、产品线及数千篇文档；
- **定向单线爬取**：在产品线列表中选择指定产品线（如 *交换机*），点击 **【开始爬取该产品线】** 进行针对性抓取。

### 3. 筛选与下载
- 进入 **【文档下载中心】**；
- 可通过顶部格式 Tab（**全部 / HDX / CHM / PDF / ZIP**）或分类级联下拉框进行筛选；
- 支持勾选多篇文档进行 **【批量下载】**，在 **【下载任务队列】** 中实时查看进度、速率与完成状态。

---

## 🛠️ 技术架构

- **后端核心**：Go 1.26+ / Gin Web Framework / Gorilla WebSocket
- **日志引擎**：`go.uber.org/zap` + `gopkg.in/natefinch/lumberjack.v2`
- **数据持久化**：GORM + `github.com/glebarez/sqlite` (纯 Go SQLite 驱动，跨平台零 CGO)
- **前端界面**：Vue 3 (Composition API) + Tailwind CSS + FontAwesome 6 (通过 `embed.FS` 嵌入打包)
- **操作系统支持**：Windows 10/11 64位 (原生支持)、Linux、macOS

---

## 📄 开源协议

本项目基于 MIT License 协议开源。
