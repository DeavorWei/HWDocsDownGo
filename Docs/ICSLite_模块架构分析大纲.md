# ICSLite 模块架构与逆向分析大纲

本文档汇总了对华为官方 `ICSLite_enterprise-zh-26.2603.3` 的逆向分析结论、远程 Kali 上的反编译产物存放位置、核心协议/接口速查，以及与 `HWDocsDownGo` 的模块映射和后续可继续借鉴的能力清单，便于后续排障与二次参考。

---

## 1. 分析对象与环境概览

| 项目 | 信息 |
| :--- | :--- |
| **原始安装包路径（本地 Windows）** | `E:\IDMDownload\ICSLite_enterprise-zh-26.2603.3` |
| **运行栈与架构** | Java 21（Class Major 65）+ Spring Boot 3 + 内嵌 Tomcat + JavaFX Tray + 32-bit C++ `Startup.exe` |
| **反编译工具** | 远程 Kali 上 `/usr/bin/cfr`（CFR 0.152） |
| **反编译成果规模** | 全量反编译 **1,570 个 Java 类**（5 组源码目录） |
| **关联连接指南** | `D:\Document\Code\EnspPro\Docs\连接远程kali.md`（使用 `SSH_ASKPASS` 非交互连接，密码不在本仓库文档中保存） |

---

## 2. 远程 Kali 文件存放位置与检索指南

- **远程主机**：`root@192.168.113.130`
- **工作根目录**：`/tmp/icslite_re/`

> [!WARNING]
> **持久化提醒**：当前 Kali 上 `/tmp` 挂载为 `tmpfs`（内存文件系统，总容量 3.9G，重启后会清空），而 `/data` 为 `ext4` 持久化盘（可用 93G）。建议在方便时执行迁移备份：
> ```bash
> cp -a /tmp/icslite_re /data/icslite_re
> ```

### 2.1 目录结构总览

```text
/tmp/icslite_re/
├── jars/                    # 提取出的原始 JAR 与 Startup.exe（共 20 个文件，约 69MB）
├── webinf_classes/          # 原始 WEB-INF/classes 字节码
└── src/                     # CFR 0.152 全量反编译后的 Java 源码（1,570 个类）
    ├── icscbb_business/     # 389 个类 — 文档库解析（HDX/HWICS）、全文检索、内容转换
    ├── icscbb_common/       # 186 个类 — 安全、验签（CMS/PGP）、适配器、校验、日志与工具
    ├── icslite/             # 840 个类 — 核心业务服务（37 个 business 子模块）与顶层服务
    ├── tray/                #  21 个类 — JavaFX 托盘与登录窗口宿主
    └── webinf/              # 134 个类 — Spring MVC Controller、Filter、AOP、DTO、Listener
```

### 2.2 `/tmp/icslite_re/jars/` 文件清单

| 文件名 | 大小 | 说明 |
| :--- | :---: | :--- |
| `icscbb-business-26.5.0-SPRINGBOOT3-SNAPSHOT.jar` | 28M | 文档引擎核心组件 |
| `icscbb_business_huawei.jar` | 2.0M | 华为业务扩展文档引擎 |
| `icscbb-common-26.5.0-SPRINGBOOT3-SNAPSHOT.jar` | 419K | 通用安全、验签、工具包 |
| `icslite-business-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 1.8M | 主业务实现（37 个子模块） |
| `icslite-certificate-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 8.9K | HOUP 证书服务 |
| `icslite-common-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 38K | ICSLite 公共常量与工具 |
| `icslite-config-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 35K | 配置读写服务 |
| `icslite-customsort-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 16K | 自定义排序服务 |
| `icslite-db-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 58K | 本地数据库封装 |
| `icslite-docnote-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 17K | 文档笔记/批注服务 |
| `icslite-download-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 45K | 下载队列与调度服务 |
| `icslite-favorites-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 11K | 文档收藏夹服务 |
| `icslite-i18n-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 122K | 国际化资源服务 |
| `icslite-offlinedownload-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 9.7K | 云端离线下载队列服务 |
| `icsLiteTray.jar` | 33M | 托盘完整包 |
| `tray_only.jar` | 122K | 托盘瘦身逻辑包 |
| `icslite-upgrade-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 23K | 客户端自升级服务 |
| `icslite-virtualfolder-service-26.3.2-SPRINGBOOT3-SNAPSHOT.jar` | 16K | 虚拟文件夹分类服务 |
| `webinf_classes.jar` | 834K | Web 层 Controller/Filter/DTO |
| `Startup.exe` | 2.4M | 32-bit C++ Windows 启动器（处理协议拉起） |

### 2.3 常用检索命令（在 Kali 上执行）

```bash
# 在全量源码中检索关键词
grep -rn "icsliteweb" /tmp/icslite_re/src/

# 定位特定类（如版本比较、下载调度、验签常量）
find /tmp/icslite_re/src -name "*VerifyConstants*.java"
find /tmp/icslite_re/src -name "*WebsocketMessage*.java"
find /tmp/icslite_re/src -name "*OnlineQuery*.java"

# 查看 CMS / OpenPGP 验签常量源码
cat /tmp/icslite_re/src/icscbb_common/com/huawei/support/icscbb/verify/constant/CMSVerifyConstants.java
cat /tmp/icslite_re/src/icscbb_common/com/huawei/support/icscbb/verify/constant/PGPVerifyConstants.java
```

### 2.4 本地原安装包关键非 Java 文件

| 相对路径（基于 `E:\IDMDownload\ICSLite_enterprise-zh-26.2603.3\`） | 用途 |
| :--- | :--- |
| `Startup.exe` | 启动器与自定义协议参数 `ICSLiteDlStart` 处理入口 |
| `uninstall.bat` | 注册表清理与卸载脚本 |
| `upgrade/urlData.json` | 升级端点配置 |
| `conf/icsLiteDefaultConfig.properties` | 默认端口、WS Origin 白名单 `icslite.websocket.allow.host` 等配置 |
| `tomcat/conf/server.xml` | 内嵌 Tomcat 端口与连接器配置 |
| `tomcat/webapps/icslite/WEB-INF/web.xml` | Servlet/Filter/Listener 映射 |
| 前端 JS：`onlinequery.js`、`offlinedownload.js`、`findsoftware.js`、`libupgrade.js`、`download.js` | 在线查询、离线下载队列、找软件、文档库升级与下载交互逻辑 |

---

## 3. ICSLite 整体模块架构大纲

### 3.1 五大源码根包职责

| 源码目录 | 包前缀 | 核心职责 |
| :--- | :--- | :--- |
| `src/icscbb_business` | `com.huawei.support.icscbb.*` | `commonsearch`（统一检索）、`contentparse`（内容解析）、`convert`（格式转换）、`hdx`（HDX 解析与导航）、`hwics`（HWICS 解析与导航） |
| `src/icscbb_common` | `com.huawei.support.icscbb.*` | `adapter`、`icsspringvalidate`（参数校验）、`log`、`operationlog`、`security`（加解密与安全过滤）、`util`、`verify`（CMS/PGP 验签与根证书常量） |
| `src/icslite` | `com.huawei.support.icslite.*` | 顶层服务（`business`、`certificate`、`common`、`config`、`customsort`、`db`、`docnote`、`download`、`favorites`、`i18n`、`offlinedownload`、`upgrade`、`virtualfolder`） |
| `src/tray` | `com.huawei.support.icslite.tray` | 托盘菜单、单实例控制、JavaFX 宿主 |
| `src/webinf` | `com.huawei.support.icslite.*` | `aop`、`constant`、`controller`、`converter`、`dto`、`filter`、`listener`、`util` |

### 3.2 `icslite/business/*` 37 个业务子模块分组

| 功能域 | 子模块 |
| :--- | :--- |
| **浏览器接管与通信** | `websocket`（`51299` WS 协议与 `WebsocketMessageFactory`）、`offlinedownload`（云端离线队列） |
| **下载与传输引擎** | `download`（单/多线程下载、分片、限速、回退）、`downloadmanage`（任务队列与诊断）、`verifylib`（CMS/PGP/CRL 校验） |
| **在线文档与软件检索** | `onlinelib`（`/icsliteweb/*` 在线查询）、`applysearch`、`search`、`softwaresearch`（HOUP 找软件）、`softwaremanage` |
| **认证、证书与配置** | `authorization`（Uniportal OAuth2 与 `mtoken`）、`config`、`preferences`、`common` |
| **本地文档库管理与升级** | `hdx`、`ics`、`libmanage`、`libloadprocess`、`doubleclicklib`（双击关联）、`upgrade`、`upgradelib`、`upgradelibcommon`、`oldapppathmanage` |
| **阅读、检索、导出与对比** | `docnav`（导航树）、`docnote`（批注笔记）、`docsort`、`customsort`、`virtualfolder`（虚拟目录）、`index`（全文索引）、`libcompare`（库对比）、`docexport`（导出）、`print`（打印）、`officepreview`（Office 预览）、`resources` |
| **调度与杂项** | `schedule`（后台巡检）、`ad`、`appdatareport` |

---

## 4. 重点模块协议、接口与关键常量速查

### 4.1 浏览器下载接管模块

- **Windows 自定义协议**：`HKCU\Software\Classes\HWToolICSLite` → `"<Startup.exe>" ICSLiteDlStart`（静默拉起，不自动开首页）
- **WebSocket 端点**：`ws://127.0.0.1:51299/icslite/websocket/dl/message/processing`，单消息缓冲上限 `textBufferSize = 1024000`
- **Origin 白名单（`icslite.websocket.allow.host`）**：
  `localhost`、`127.0.0.1`、`support.huawei.com/cn/ru`、`info.support.huawei.com/cn/ru`、`easyget.beta.huawei.com/cn/ru`、`netlive.gts.huawei.com`、`netlive-de/mx/ae.gts.huawei.com`
- **10 类 WS RPC `type`（`WebsocketMessageFactory`）**：
  - 版本握手（统一返回 `"10000"`）：`support_websocket_server_version`、`support_websocket_houp_server_version`、`support_websocket_nceeasyget_server_version`、`icslite_common_websocket_server_version`
  - 目录交互：`support_default_dir`、`support_new_dir`、`support_choose_dir`
  - 查重与下发：`support_repeat_task`、`support_dl`（切到下载页）、`icslite_common_dl`（静默入队）
- **任务 DTO**：`{taskType, fileName, downloadUrl, downloadDir, repeated, offeringDir}`
- **下载域名白名单**：`download.huawei.com`、`download.houp.huawei.com`、`support.huawei.com`、`houp.huawei.com`、`s.houp.huawei.com`
- **云端离线队列接口（需请求头 `ssouuid`）**：
  - `GET /icsliteweb/api/offlinedownload/list/count`
  - `GET /icsliteweb/api/offlinedownload/list?size=N`

### 4.2 产品文档检索、版本引擎与本地包结构

- **`/icsliteweb/*` 接口集群**：
  - 全量产品名（免鉴权）：`/icsliteweb/api/clientdocinfo/getprodnames?lang=all&domaintype=all`
  - 产品版本清单：`/icsliteweb/api/clientdocinfo/getprodvers`
  - HDX/HWICS 文档包列表：`/icsliteweb/api/clientdocinfo/getdocinfos`
  - Office/PDF/多媒体检索：`/icsliteweb/api/clientdocinfo/getofficedocinfos`
  - 按 NID 批量查询：`/icsliteweb/rest/v1/getdocinfosbynids`
  - 批量下线检测（每批 10 条）：`/icsliteweb/rest/v1/docofflineinfos`
- **模糊联想算法（`OnlineQueryUtils.getMaxCommonSubStrLen`）**：基于最长公共子串动态规划排序。
- **版本比较规则**：
  - **VRC**：补齐 `C00`，处理 `&` 叠加态取最高 `Cxx`。
  - **RCL**：校验第 8–11 位客户定制码一致后剥离再比较。
  - **DOT / LibVersion**：点分版本与 `Draft A..Z` / 两位数字版本比较。
  - **自动升级判定（`HdxAutoUpdate`）**：支持 `0/1/V/R/C/L/P/ALL` 跨度级别，强制 `(GPI)` 隔离。
- **本地包内元数据与导航路径**：
  - **HDX**：`profile.xml`；导航 `newnavi.xml` / `nav/*.xml` / `nav.xml` / `documents.xml` / `toc.xml`
  - **HWICS**：`resources/infocenter_service/profile.xml`；导航 `resources/infocenter_service/map/*.xml`

### 4.3 下载调度、响应头诊断与多源路由

- **`partNo` 来源路由（`DownloadSingleUtils`）**：
  - `3001` / `H<数字>`：软件；`4001`：HWICS；`6001`：HDX；`8001`：主 HTML；`x001` / `Hp<数字>`：PGP `.asc`；`x002` / `Hc<数字>`：CMS `.p7s`
- **响应头诊断**：回溯最终响应及最多 6 跳重定向头，提取 `ErrCode`、`ErrDescZh`、`ErrDescEn`、`ErrRedirectUrl`、`SHA256`。
- **HOUP 回退规则**：`download.houp.huawei.com?...` 发生 IO 故障时，回退至 `https://download.huawei.com/dl/download.do?actionFlag=download&<query>`。
- **分片与解压**：100MB `.info` 原子续传指针；解压前校验可用磁盘空间 > `4 * zipSize`。

### 4.4 认证、HOUP mTLS、验签与系统代理

- **Uniportal OAuth2（`UniportalAuthorizationBusinessHandler` + `JfxLoginPageStrategyHandler`）**：
  - 登录页：`https://uniportal.huawei.com/uniportal1/?wap=1&x_app_id=com.huawei.support.infocenter&lang=%s&redirect=https://consumer.huawei.com&v=26.2603.3&deviceId=%s`
  - UA 追加 `windowsprogram`，JS 桥接 `window.external.intoProgram(base64Json)` 回调 `mtoken`（TTL 360 天）
  - Token 交换：`POST https://support.huawei.com/icsliteweb/api/oauth2/token`（返回 `ssouuid` + 25 分钟 TTL 的 `token`）
  - 注销：`POST https://support.huawei.com/icsliteweb/api/oauth2/cslogout`
  - `mtoken` 失效码：`IDC-03-00015`、`IDC-03-00018`、`IDC-03-00022`、`IDC-03-00056`
- **HOUP mTLS 与找软件（`CertificateBusinessHandler` + `SoftwareSearchBusinessHandler`）**：
  - CSR：RSA 4096、`SHA512WithRSA`，Subject `C=CN, O=Huawei, OU=ICS_LITE, CN=<deviceId>`
  - 签发：`POST https://houp.huawei.com/clientservice/v1/cert/icslite/issue`（参数 `certReqFile`）
  - 续期（<30 天）：`POST https://s.houp.huawei.com/clientservice/v1/cert/renew`
  - 找软件端点（`https://s.houp.huawei.com`，Header `lang: zh`）：`/clientservice/v1/softwarelist/{productline,product,version,file,search/suggest}`、`/clientservice/v1/document/detail/list`、`/clientservice/v1/version/release/properties`，以及 `POST https://support.huawei.com/icsliteweb/api/soft/version/list`
  - `convertToPbiId`：`domain == "1"` 加前缀 `PBI2-`，否则 `PBI1-`
- **CMS / OpenPGP 验签（`VerifyFileDownloadThread`）**：
  - Root CA：`Huawei Integrity Root CA - G2`，OID `1.3.6.1.4.1.2011.201.1.3.4`（见 `CMSVerifyConstants.java`）
  - OpenPGP 公钥：内置 RSA（2013）与 ECC（2021–2026）两份公钥（见 `PGPVerifyConstants.java`）
  - CRL URL：`https://download.huawei.com/dl/download.do?actionFlag=download&nid=ICSLITE1000000014&partNo=3001&mid=SUP_ICSLITE&path=false`
- **系统代理（`IeProxyUtils`）**：调用 `winhttp.dll` 的 `WinHttpGetIEProxyConfigForCurrentUser` 读取当前用户代理配置。

---

## 5. 与 `HWDocsDownGo` 映射及后续可借鉴清单

### 5.1 已借鉴落地模块对照

| ICSLite 模块 | `HWDocsDownGo` 对应实现 | Commit |
| :--- | :--- | :---: |
| `onlinelib` | `internal/crawler/icslite_client.go`、`internal/api/icslite_handlers.go` | `0ff49e5` |
| 版本比较与 `HdxAutoUpdate` | `internal/version/version.go` | `0ff49e5` |
| 下载错误头诊断 / SHA-256 | `internal/downloader/headers.go`、`internal/downloader/task.go` | `0ff49e5` |
| HDX/HWICS `profile.xml` 扫描 | `internal/scanner/pkgmeta.go`、`internal/scanner/scanner.go` | `0ff49e5` |
| `websocket` + `offlinedownload` | `internal/browserdl/`、`--dl-start` | `91dbd0c` |
| 分片续传 / 限速 / CPU 退避 / 解压 / 回收站 / CSV | `internal/downloader/{chunks,ratelimiter,cpumonitor,pipeline}.go` | `91dbd0c` |
| `authorization` + 凭据加密 | `internal/auth/{uniportal,dpapi_*}.go` | `91dbd0c` |
| `IeProxyUtils` 系统代理 | `internal/proxy/` | `df7a5dd` |
| `certificate` + `softwaresearch` | `internal/houp/` | `df7a5dd` |
| `verifylib`（CMS/PGP/CRL） | `internal/verify/` | `df7a5dd` |
| `favorites` + `schedule` | `internal/schedule/`、`store.FavoriteDoc` | `df7a5dd` |
| `docnav` + `libcompare`（TOC 级） | `internal/reader/{reader,diff}.go` | `df7a5dd` |

### 5.2 后续值得继续借鉴的 ICSLite 模块

| 优先级 | ICSLite 模块 | 建议借鉴点 |
| :---: | :--- | :--- |
| 中 | `index` / `search` / `commonsearch` | 为本地已下载 `.hdx`/`.hwics` 构建离线全文倒排索引（如纯 Go `bleve` 或 SQLite FTS5），支持跨文档库正文秒搜 |
| 中 | `libcompare`（正文级） | 当前已实现 TOC 目录级 Diff，可进一步借鉴其主题 HTML 正文差异比对与高亮输出 |
| 中 | `doubleclicklib` | 注册 `.hdx`/`.hwics` 文件关联，实现双击本地文档包直接唤起 `HWDocsDownGo` 离线阅读器 |
| 低 | `docnote` | 离线阅读时的段落高亮、书签与本地笔记批注存储 |
| 低 | `virtualfolder` | 支持用户对本地文档库按项目/客户建立虚拟文件夹归类 |
| 低 | `docexport` / `print` | 将选中章节批量导出为合并 HTML/Markdown 或打印友好视图 |
| 低 | `customsort` / `docsort` | 文档列表与目录树的自定义拖拽/规则排序持久化 |
| 低 | `officepreview` | 对已下载的 PDF/DOCX/XLSX 提供内置预览支持 |
| 低 | `appdatareport` | 精简为纯本地诊断报告导出（一键打包脱敏配置、日志与环境信息，便于排障） |
