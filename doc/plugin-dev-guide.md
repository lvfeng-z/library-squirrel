# Library Squirrel 插件开发指南

> 本文档是插件开发的权威指南，面向插件开发者。描述的能力与 `library-squirrel-sdk` 的 `dto.PluginContext` 接口严格一致。

## 一、概述

Library Squirrel 通过插件扩展支持的站点（pixiv、本地导入等）与 UI。插件是**独立可执行程序**（Windows 下 `.exe`），由主程序以**子进程**方式启动，通过 **gRPC** 通信。

主程序使用 [hashicorp/go-plugin](https://github.com/hashicorp/go-plugin) 库管理插件子进程的完整生命周期：进程启动、握手鉴权（MagicCookie）、gRPC 通道建立、崩溃检测、优雅关闭（先发 `Shutdown` RPC 等待插件清理，超时后强制终止）；Windows 下还通过 Job Object 将子进程归组，主进程异常退出时自动终止所有插件子进程，避免残留。插件侧调用 `sdkplugin.Serve(...)` 即接入这套机制（握手密钥与插件名由 SDK 固化，开发者无需关心）。

### 两种插件模式

| 模式 | 入口文件 | 子进程 | 适用 |
|---|---|---|---|
| **运行时插件** | 需要 `entryFile` | 需要 | 需要 Go 子进程能力的插件：WorkFetcher（作品拉取）、SiteBrowser（站点浏览）、工具型（库查询 + 声明式前端扩展，无 WorkFetcher，见第四节） |
| **纯 UI 插件** | 不需要 | 不需要 | 仅提供 Slot 扩展（菜单、视图、弹窗、嵌入组件、入口卡片等） |

### 扩展点

| 扩展点 | 注册方式 | 说明 |
|---|---|---|
| workFetch | **声明式**（`extensions.workFetch`，宿主激活期派生注册；Go 侧实现 `sdkdto.WorkFetcher`） | 处理资源下载任务生命周期 |
| SiteBrowser | **声明式**（`extensions.siteBrowsers`，宿主激活期派生注册） | 打开/关闭站点浏览器 |
| URL 监听 | **声明式**（`extensions.workFetch[].urlPatterns`，激活期派生索引） | 匹配的 URL 创建任务时路由到该条目 |
| siteAuthorFetch | **声明式**（`extensions.siteAuthorFetch` 数组条目，可多实例，契约 v11 起） | 站点作者信息拉取 |
| Slot: `view` | **声明式**（`plugin.json`） | 新增独立路由页面 |
| Slot: `replaceView` | **声明式** | 替换主程序已有页面（覆盖路由 component） |
| Slot: `embed` | **声明式** | 插入主程序具名插槽位 |
| Slot: `dialog` | **声明式** | 弹窗（模态层） |
| Slot: `menu` | **声明式** | 菜单项（跳转关联 view） |
| Slot: `siteBrowserList` | **声明式** | 站点浏览器入口卡片 |

### 插件依赖 SDK

```bash
go get github.com/lvfeng-z/library-squirrel-sdk
```

插件接口（`PluginContext`、`WorkFetcher`、`SiteBrowser`、`WindowOptions` 等）定义在 SDK 的 `dto` 包。

**本地协同开发 SDK**：若需同时改 SDK（跨仓库），在插件 `go.mod` 加 replace 指令指向本地 SDK 源码：

```
replace github.com/lvfeng-z/library-squirrel-sdk => ../library-squirrel-sdk
```

发布前确认 replace 不打包进正式版本（build.ps1 打包时注意），确保用正式 SDK 版本。

## 二、快速开始

最小运行时插件（含一个 WorkFetcher）：

```go
package main

import (
    sdkplugin "github.com/lvfeng-z/library-squirrel-sdk/plugin"
    sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

func main() {
    handler := &MyWorkFetcher{}
    sdkplugin.Serve(
        sdkplugin.WithWorkFetcher(handler),   // 只提供实现体；扩展点条目与元数据住清单
        sdkplugin.WithActivate(func(ctx sdkdto.PluginContext) {
            // 激活回调里做插件自身初始化（注入 ctx、拉起自持资源等）；
            // 扩展点注册已声明化：条目见下方 plugin.json，宿主激活期按清单派生注册
        }),
    )
}

// MyWorkFetcher 实现 sdkdto.WorkFetcher 接口（见第六节）
type MyWorkFetcher struct{}
// ... 实现 8 个方法
```

对应 `plugin.json`（条目元数据是唯一源：`name` 必填，URL 监听写在条目级 `urlPatterns`）：

```json
{
  "id": "com.author.myPlugin",
  "name": "myPlugin",
  "version": "1.0.0",
  "author": "author",
  "entryFile": "my_plugin.exe",
  "contractVersion": 26,
  "activation": {"type": 1},
  "extensions": {
    "workFetch": [
      {"id": "main", "name": "我的作品拉取", "description": "处理下载",
       "urlPatterns": ["https?://example\\.com/.*"]}
    ]
  }
}
```

> **关键**：插件入口是 `sdkplugin.Serve(opts...)`（`github.com/lvfeng-z/library-squirrel-sdk/plugin` 包，全选项化、无必填参数），在 `main` 函数中调用。`WithActivate` 的回调签名是 `func(ctx sdkdto.PluginContext)`——这是 SDK 唯一约定的 Activate 形式。

## 三、plugin.json 清单

### 顶层字段

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `id` | string | 是 | 插件标识（**= publicId 身份键**，反向域名格式 `com.作者.名称`，安装期强校验字符集与段结构） |
| `name` | string | 是 | 显示名称 |
| `version` | string | 是 | 语义化版本 |
| `author` | string | 是 | 作者（纯展示属性，不参与身份键） |
| `description` | string | 否 | 描述 |
| `entryFile` | string | 条件必填 | 可执行文件名（运行时插件必填，纯 UI 插件不需要） |
| `activation.type` | number | 是 | `0`=手动激活，`1`=启动时自动激活 |
| `contractVersion` | number | 是 | 编译期契约版本（主程序据此协商加载，见「契约版本协商」）。**显式手填、不随 SDK 自动跟随**——SDK 升版后须自行改本字段；当前 = 26 |
| `configSchemaVersion` | number | 否 | 配置 schema 版本（0/缺省=legacy 不管理；启用配置迁移时从 1 起递增，见 8.3）。与 contractVersion 正交：前者管插件配置结构，后者管 host↔plugin 协议 |
| `settings` | `[SettingDeclaration]` | 否 | 用户可配置项声明，住清单根级（见「settings 用户设置声明」与 8.2）；`extensions` 子对象内出现 `settings` 键（值 `null` 亦然）即判不合格 |
| `settingsResolver` | `{script, contractVersion}` | 否 | 设置驱动参与度 resolver 声明：`script` 为住插件包根目录的脚本文件名、`contractVersion` 当前唯一受支持值 1；安装时对脚本做在场/体积/语法/默认值 dry-run 校验，见 8.4 |
| `settingsPage` | string | 否 | 自定义设置页：指向本插件一个 `kind=view` 前端扩展条目的 id（安装期校验所指条目存在且 kind=view，否则拒载；缺省走标准设置弹窗）。声明后插件管理页「设置」直达该页面（替代式，标准弹窗不再出现），见 6.3.1 |
| `settingsPresent` | string | 否 | 设置页呈现形式：`route` 整页路由（缺省）/ `dialog` 宿主弹窗壳（条目只入注册表不挂路由）。仅当 `settingsPage` 非空时有意义——在场而 settingsPage 缺席、取值非法、或 dialog 呈现条目被 menu 条目引用时安装期拒载，见 6.3.1 |
| `extensions` | object | 是 | 能力包声明集合（见下与「能力声明」） |

> 身份键与五条版本轴（version/contractVersion/configSchemaVersion/plugin_data schemaVersion/buildId）的全貌与变更时机速查，见第十八节。

### extensions 字段

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `workFetch` | `[{id, name, description?, options?, siteKey?, urlPatterns?, interruptOnlyAfterExecution?}]` | 三选一 | 作品拉取声明（清单声明 + 宿主激活期派生注册）；`name` **必填**（派生注册表元数据唯一源）；`options` 为该条目启用的可选方法组（内置枚举，见「能力声明」）；`siteKey` 为条目级可选的站点域声明（自由串，见「能力声明」）；`urlPatterns` 为该条目的 URL 监听模式（正则串数组，可选，见下「校验规则」）；`interruptOnlyAfterExecution` 为条目级可选的中断通知契约声明（布尔，见「中断通知契约声明」） |
| `siteBrowsers` | `[{id, name, description?}]` | 三选一 | SiteBrowser 声明（清单声明 + 宿主激活期派生注册）；`name` **必填** |
| `siteAuthorFetch` | `[{id, name, sites}]` | 否 | 站点作者信息拉取能力包（**数组，一插件可多实例**）；`id` 插件内唯一、`name` 必填（冲突选择器展示「插件名 · 条目名」）、`sites` 为该条目服务的站点键清单（作用域 = 归属），见「能力声明」 |
| `resourceTypes` | `[ResourceTypeDeclaration]` | 否 | 自定义资源类型声明（自契约 v9 起住本段，段存在即启用，见「自定义资源类型声明」） |
| `frontendExtensions` | `[FrontendExtensionDeclaration]` | 三选一 | UI 前端扩展（声明式注册，见 6.3） |

**校验规则**（安装时）：
- `id/name/version/author` 必填。
- `extensions` 必须存在，且 `workFetch/siteBrowsers/frontendExtensions/siteAuthorFetch` 至少一个非空（纯 `siteAuthorFetch` 插件可安装，需 `entryFile`）。
- `entryFile` 仅在含运行时扩展点（workFetch / siteBrowsers / siteAuthorFetch）时必填；纯 UI 插件可省略。
- 条目 `name` 一律必填（`workFetch`/`siteBrowsers`/`siteAuthorFetch` 三类条目同规）——派生注册表与候选展示的元数据唯一源是清单。
- `extensions.siteAuthorFetch` 与 `extensions.workFetch[]` **安装时强校验**：`siteAuthorFetch` 须为非空数组、条目 `id` 非空且插件内唯一、`sites` 非空且每项为 SDK 站点注册表内的已注册键；`urlPatterns` 可选，但在场须为非空数组且逐项可编译；`options` 每项须为内置可选方法组枚举值。不合格即拒收并点名不合格项（`backend/plugin/extension/loader.go:262-325`，安装闸门 `backend/plugin/service.go:344-346`）。旧单对象形态 `{"sites": [...]}` 已不受支持（v11 起）。
- 顶层残留 `capabilities` 键（值恰为 `null` 亦然）即判**未迁移**：安装时拒收、加载时跳过（`backend/plugin/extension/loader.go:240-241`）。
- `extensions` 子对象内 `settings` 键在场（值恰为 `null` 亦然）即判不合格——用户设置项声明须住清单根级 `settings` 段。
- 顶层 `settingsPage` 非空时，所指 `frontendExtensions` 条目必须存在且 `kind=view`，否则拒载（见 6.3.1）。
- 顶层 `settingsPresent` 取值限 `route`/`dialog`（缺省 `route`）；在场而 `settingsPage` 为空、或 dialog 呈现条目被 menu 条目引用（防菜单点开无路由可跳）时拒载（见 6.3.1）。
- 其余枚举值（kind/contentType/position/settings.type）**安装时不校验**，错误值在激活/运行期暴露，请自行核对拼写。

### 前端扩展声明

```jsonc
{
  "id": "my-view",
  "name": "我的视图",
  "description": "可选描述",
  "kind": "view",          // embed | view | replaceView | dialog | menu | siteBrowserList（Slot）| resourceViewer（Handler）
  "order": 100,
  "content": { /* 按 kind，见下 */ }
}
```

**content 按 kind：**

| kind | content 字段 | 说明 |
|---|---|---|
| `embed` | `{contentType, source, position, props?}` | 插入主程序具名插槽位（position = 插槽位标识，主程序定义） |
| `view` | `{contentType, source, title?, props?}` | 新增独立路由页面 |
| `replaceView` | `{contentType, source, target, props?}` | 替换主程序已有页面（target = 路由 name） |
| `dialog` | `{contentType, source, props?}` | 弹窗（模态层） |
| `menu` | `{icon?, viewId?, children?}` | 菜单项（点击跳转关联的 view slot；children 递归）。icon 两形态：插件内图片相对路径（自动转完整 URL）或宿主图标名引用 `ep:<Name>`（见下「宿主图标名引用」） |
| `siteBrowserList` | `{icon?, extensionId}` | 站点浏览器入口卡片（extensionId 必须等于某 siteBrowsers 的 id） |
| `resourceViewer` | `{contentType, source, resourceType, props?}` | 资源渲染器（Handler 被动响应型；resourceType = 资源类型查找键，渲染器接收 `{context: render.Context}` props——独立于主程序展示 DTO 的断链契约，见「资源渲染器契约」） |

**contentType 与 source 格式：**

| contentType | source 格式 | 说明 |
|---|---|---|
| `precompiled` | `{js, css?}` | 预编译 JS/CSS（推荐，性能最佳） |
| `vueSource` | `{vue, js?, css?}` | Vue SFC：`vue` 为源文件，`js/css` 为可选预编译缓存（存在则跳过运行时编译） |
| `code` | JS 代码字符串（行内） | 通过 `new Function` 执行，**不注入 Vue/WailsRuntime** |
| `html` | `{html}` | HTML 文件 |

> source 中的相对路径（`code` 类型除外）由后端自动转为 `http://wails.localhost:{port}/plugin/{author}/{id}/{cacheKey}/...` 完整 URL（cacheKey 为缓存键 = plugin.json `buildId`，未打标包回落 version）。

**宿主图标名引用（menu 的 icon）：**

`icon` 除插件内图片相对路径外，可写 `"ep:<图标名>"` 引用宿主内置的 Element Plus 图标——矢量渲染、随主题色与字号缩放，与内置菜单同构，无须打包图片资产。可用名以宿主注册表为准（`frontend/src/utils/PluginIcon.ts`）：`MessageBox`、`HomeFilled`、`Discount`、`User`、`Star`、`List`、`Link`、`Share`、`TakeawayBox`、`Setting`、`Guide`、`Coordinate`、`Delete`、`FolderChecked`、`Brush`。未命中的名字按图片路径兜底（加载失败显示兜底图标）并有控制台告警。仅 `menu` 支持（含 children 子项）；`siteBrowserList` 的 icon 仍为图片相对路径。

### settings 用户设置声明（清单根级）

用户设置项声明住 plugin.json **根级** `settings` 段——`extensions` 段只承载能力包声明，其子对象内出现 `settings` 键（值 `null` 亦然）清单即被判不合格：

```jsonc
"settings": [
  {
    "key": "downloadQuality",        // 必填，插件内唯一
    "type": "select",                // string | integer | boolean | select
    "title": "下载质量",              // 必填
    "description": "默认下载图片质量",
    "default": "original",           // 默认值（统一以 string 存储）
    "encrypted": false,              // true 时加密存储 + 前端密码框
    "group": "下载",                 // 分组（同组用分隔标题展示）
    "order": 1,                      // 组内排序
    "options": [                     // 仅 select 必填
      {"label": "原图", "value": "original"},
      {"label": "压缩", "value": "compressed"}
    ],
    "min": 0,                        // 仅 integer
    "max": 100                       // 仅 integer
  }
]
```

声明后，主程序在**插件管理页**自动渲染设置表单，用户编辑后存入插件自存信息；插件用 `ctx.GetValue(key)` 读取（见 8.2）。

### 契约版本协商

`contractVersion` 是插件与主程序之间的**业务契约版本**（整数），与 go-plugin 的传输层 `ProtocolVersion` 分工（传输握手 / 业务契约）。主程序持有 `currentContractVersion`（当前 26，直接引用 SDK `transport.ContractVersion` 常量，`backend/plugin/extension/loader.go:45`）与 `minSupportedContractVersion`（当前 26，`backend/plugin/extension/loader.go:51`），插件 manifest 声明自己编译时锁定的 `contractVersion`。**该字段是 plugin.json 的显式手填字段，不随 SDK 自动跟随**——SDK 提升 `ContractVersion` 常量后，你必须自行把它改到 plugin.json 里；漏改即被主程序按「过旧」拒载。

**校验**（安装期预检 + 加载期终检，硬拒绝 + 清晰提示）：
- 插件 `contractVersion` > 主程序 `current` → 插件太新，拒（提示升级主程序）。
- 插件 `contractVersion` < 主程序 `minSupported` → 插件太旧，拒（提示升级插件）。
- 缺字段（`contractVersion` 缺省 = 0）→ 视作低于 `minSupported`，拒（提示在 plugin.json 声明 contractVersion）。

**版本史**（生成区块，勿手改——单一源 = SDK `transport.ContractHistory`〔`library-squirrel-sdk/transport/contract.go`〕，由主仓 `backend/plugin/extension/contract_version_test.go` 的 `TestDevGuideContractHistorySync` 校验同步；修改流程 = 改 SDK 表〔bump 常量 + 追加条目〕→ 运行该测试 → 按失败信息中的期望文本整段替换标记间内容。历史条目一律以现行段名记扩展点，旧名沿革见第 12 条）：

<!-- contract-history:begin -->
- 1 — 初始契约：A 类 proto 单源、能力声明化、render.Context 断链契约。
- 2 — GetValue/GetAllValues 返回带 schemaVersion（配置 schema 版本感知）。
- 3 — 资源类型扩展：插件可经 manifest `resourceTypes` 段声明自定义 ResourceType，audio 作为内置资源类型。
- 4 — StoreSpec 加 `expectedSha256`（来源侧声明期望哈希，下载完整性校验）；Task 删 `pendingResourceId`（主程序任务执行面暂存模式改造，资源定位改由主程序按 task_id 直查，插件零消费）。
- 5 — 落盘路径查询 RPC（GetStoreRelPath）整链退役：最终落盘路径改由 SDK `storepath` 派生函数本地推导（插件据任务身份 + specs 顺序自算，见 6.1 StoreSpec 顺序确定性条款），插件不再向主程序查询；主程序 `minSupportedContractVersion` 同步升 5，未声明版本的插件拒载。
- 6 — 新增 `LibraryQuery` 库查询服务（Tier 1 只读：作品/资源与 store/作者/标签/作品集/站点/工作目录查询，身份键复合寻址、无界集合强制分页、默认只返回活数据，21 个端点见 5.1）；删除 HostService 死声明 `GetWorkSetBySiteWorkSetId`（无桥接无调用的废弃 RPC，查询能力吸收为 `LibraryQuery.GetWorkSetBySiteKey`，按 (site_key, site_work_set_id) 复合键寻址——删 RPC 属破坏性变更故升版）。主程序 `minSupportedContractVersion` 保持 5（v5 既有捆绑包仍可加载；升 6 属发布时重建捆绑包的动作）。
- 7 — 周边数据写面契约（作品及周边数据统一写面首期）：任务声明期周边三 DTO（`TaskSiteAuthorDTO`/`TaskSiteTagDTO`/`TaskWorkSetDTO`）加可选 `siteKey` 字段——周边数据跨站寻址：声明站点≠作品站点时 find-only 引用既有行（宿主按站点表键解析，未注册键/缺行报错，不建行不改行），缺省空=作品所属站点（本站 upsert 行为不变，见 6.1「作品及周边数据写面契约」）。加字段向前兼容，作为周边写面新能力标识升版——主程序 `minSupportedContractVersion` 保持 5（v5/v6 插件混装载不受影响）。
- 8 — 关联级维度体系（tag namespace 与 author role 同构为作品-实体关联行上的开放维度）：ns 从 site_tag 实体行收回关联级——`SiteTagInfo` 删 `Namespace` 字段（字段号 6 reserved 不复用，删字段属源级破坏），`TaskSiteTagDTO.Namespace` 保留、语义=本作品上该标签的关联级 ns；role 同构补齐——`TaskSiteAuthorDTO` 加 `RoleName` 声明面，`ListAuthorsByWorkId` 返回面由实体级 DTO 整体改为关联条目（`WorkLocalAuthorEntry`/`WorkSiteAuthorEntry`，与标签侧 ListTagsByWorkId 返回形态对称，携带关联级 role_name）——返回消息字段类型更换属线级破坏（旧编译插件按旧消息类型解析会错读）。主程序 `minSupportedContractVersion` 同步升 8（v8 以下插件拒载，捆绑包随之重建）。
- 9 — 插件声明面重构（能力包模型）：顶层 `capabilities` 段取消，其声明移入 `extensions` 段——`siteAuthorFetch` 携 `sites` 作用域、`workOrderQuery` 与 `workSetRelationQuery` 下沉 `workFetch[].options`、`resourceTypeProvider` 取消（`resourceTypes` 迁入 `extensions` 段后「段存在即启用」），门控粒度相应改为（插件, 扩展点）条目级；站点归属自判机制退役——插件侧身份键比对辅助、跨进程未归属错误信号及其 gRPC 状态码转译与宿主侧判定一并删除，作者拉取候选改由宿主按插件已声明的站点范围收窄，插件不再自判归属。声明面结构更换与导出符号删除属源级破坏——主程序 `minSupportedContractVersion` 同步升 9（v9 以下插件拒载，捆绑包随之重建）。
- 10 — 插件清单结构变更：用户设置项声明（settings 段）住清单根级（`extensions` 段只承载能力包声明，不承载 settings 子段，其子对象内该键在场即判不合格）。段位置变更属宿主读清单的源级破坏——主程序 `minSupportedContractVersion` 同步升 10（低于 10 的清单在加载期拒收，捆绑包随之重建）。
- 11 — 注册面声明化 + siteAuthorFetch 实例化：`extensions.siteAuthorFetch` 由单对象 `{sites}` 改数组 `[{id,name,sites}]`（条目 id 插件内唯一、name 必填）；拉取请求 `FetchSiteAuthorInfoRequest` 加 `extensionId`（候选粒度从插件升为（插件, 条目）全键，插件侧服务端按条目 id 分派、未命中报 InvalidArgument，`WithSiteAuthorFetcher` 改为按条目可多次注册）；`workFetch`/`siteBrowsers` 的 `name` 变必填并由宿主激活期按清单条目派生注册（元数据 name/description 取清单）；`workFetch[]` 加可选 `urlPatterns`（URL 监听迁清单，宿主激活期建派生索引）；HostService 五个运行时注册/监听 RPC（RegisterTaskHandler/RegisterSiteBrowser/UnregisterSiteBrowser/RegisterUrlListener/UnregisterUrlListener）与 `PluginContext` 对应方法整体退役。删 RPC 属线级破坏——主程序 `minSupportedContractVersion` 同步升 11（v10 及以下插件包拒载并提示升级，捆绑包随之重建）。
- 12 — 扩展点正名：作品拉取扩展点（workFetch / WorkFetcher / WorkFetchService）由上一代旧名（taskHandlers / TaskHandler / TaskHandlerService）正名而来——清单段名、SDK 接口与选项、gRPC 服务名、宿主侧类型与状态字段一并更换。清单段名更换属宿主读清单的源级破坏、gRPC 服务名更换属线级破坏——主程序 `minSupportedContractVersion` 同步升 12（v11 及以下插件包拒载并提示升级，捆绑包随之重建）。
- 13 — 用户决策偏好域（插件偏好记忆）：HostService 线级新增 `GetPreference`/`SetPreference`/`ListMyPreferences` 三 RPC（插件经用户问答沉淀的决策记忆，与 `plugin_storage` 配置面正交，见 8.5；无删除 RPC——删除仅经宿主记忆管理面），SDK `PluginContext` 配套三方法。线级新增、非破坏——旧插件不调新 RPC，契约 12 插件在新宿主照常运行，故 `minSupportedContractVersion` 维持 12；新插件对旧宿主调用偏好面得 gRPC `Unimplemented`（降级纪律见 5.1「Unimplemented 降级」），既有面不受影响。
- 14 — 流等待期心跳（插件在流式 RPC 的 handler 执行期周期向该流发送的保活块，语义=「本等待点有界且仍在推进」，Create/Start/Resume 三流一次定形）：CreateChunk/StreamChunk 双流 oneof 各增 Heartbeat 态（共享空消息 Heartbeat，留字段扩展位），`ActivateRequest` 增 `host_contract_version` 协商字段（宿主随 Activate 下发自身契约版本，插件侧运行时门控心跳发送——旧宿主上心跳 no-op，线形态与升级前一致）；SDK 新增通用心跳上报器（并发安全+限频+handler 返回后关闭）与两条接入通道（Create 可选接口 HeartbeatCreateFetcher、Start/Resume ctx 注入 HeartbeatFromContext），维持宿主的流空闲检测窗（越过 Create 首块 / Start·Resume 首响应的 60 秒空闲超时，见 6.1「流等待期心跳」）。线级新增非破坏（不接入心跳的插件含全部旧插件线形态零变化）——`minSupportedContractVersion` 维持 12；作为能力标识升版的依据=proto 新增共享消息与两流新 payload 态，宿主据此认定对心跳块的容忍度；契约 14 的插件包对旧宿主仍在加载期被拒。
- 15 — 宿主代理解析服务：HostService 线级新增 `ResolveProxy` RPC（插件出网代理三级检测收归宿主：显式 > Windows 系统代理〔注册表〕> 环境变量，按请求目标地址匹配 scheme/NO_PROXY，逐请求现查无缓存；SDK `proxy` 包以默认 Transport 消费，见 7.1），SDK `PluginContext` 配套 `ResolveProxy` 方法 + `proxy` 包默认 Transport 构造器（RPC 决议每请求求值、每次调用 1 秒超时预算，失败/超时/Unimplemented 降级为「显式 > 环境变量」，请求不因解析失败或超时而失败）。线级新增、非破坏——旧插件不调新 RPC，契约 12 插件在新宿主照常运行，故 `minSupportedContractVersion` 维持 12；新插件对旧宿主调用解析面得 gRPC `Unimplemented`（SDK `proxy` 包走降级链，降级纪律见 5.1「Unimplemented 降级」），既有面不受影响。
- 16 — 插件设置变更通知：PluginLifecycle 线级新增 `SettingChanged` 一元 RPC——宿主在 SaveSetting/ResetSetting 落库成功后向已激活插件异步推送 {source, keys} 纯通知（source=save/reset + 变更键集），响应 Empty 无回执面（处置语义由插件处置函数自理，SDK 经 `WithSettingChangeHandler` 注册处置函数，见四节「插件入口」）。线级新增、非破坏、纯通知无回执——未注册处置函数时 SDK 空操作+debug 日志（旧插件内嵌 Unimplemented 兜底，宿主静默降级；新插件对旧宿主只是收不到通知），宿主侧通知尽力而为（插件未激活跳过、发送失败/超时降级为 debug 日志），不构成保存流程的失败面——`minSupportedContractVersion` 维持 12，既有面不受影响。
- 17 — 本地导入作者关联级角色声明面：`LocalAuthorDTO` 加可选 `RoleName` 字段——作品声明（`WorkResponse.localAuthors`）携带本地作者时随条目声明关联级 role，落点为作品-作者关联行、不写作者实体（语义与站点侧 `TaskSiteAuthorDTO.RoleName` 同构，空=无 role）。加字段向前兼容（旧插件不填该字段线形态零变化），作为本地导入解析新能力标识升版——主程序 `minSupportedContractVersion` 维持 12，既有插件混装载不受影响；声明契约 17 的插件包对 current<17 的旧宿主仍在加载期被拒。
- 18 — Create 流意图信号收尾：CreateChunk oneof 新增 `CreateIntent` 块（`CreateIntentKind` 枚举两态：转入解析/已取消 + 提示文案）——插件经 Create 流显式声明「本流不产出任务」的成功收尾意图（如本地导入确认弹窗后转入解析视图、用户取消），块必为流的最后一块，宿主消费为成功零任务 + Msg=文案（区别于 error 块的失败收尾）；SDK `TaskCreateResult` 配套 `SetIntent`/`Intent`。加字段向前兼容（旧插件不发该块线形态零变化），作为意图信号新能力标识升版——主程序 `minSupportedContractVersion` 维持 12，既有插件混装载不受影响；声明契约 18 的插件包对 current<18 的旧宿主仍在加载期被拒。
- 19 — 子行归属键（跨站产出规范落地首期）：`TaskCreateChildResponse` 加可选 `siteKey` 字段——子任务声明自身归属域键（作品身份落库域，仍受宿主站点表存在性校验），空=继承父应答站点键（既有行为不变）。线级上字段本身可缺省（旧插件不填、形态零变化），但本版经裁定为破坏性分界升版：兼容矩阵按硬边界收紧、不留 12-18 混装载状态——主程序 `minSupportedContractVersion` 同步升 19（v18 及以下插件包在新宿主加载期拒载并提示升级，捆绑包随之重建）。
- 20 — 库内作品集名全集分页查询（集名互证索引）：LibraryQuery 线级新增 `QueryLocalWorkSets` RPC（互证索引用：无过滤条件、按行 id 升序确定性分页，响应条目=集行 id+展示名〔site_work_set_name 缺省回退 nick_name、两名皆空不出条目〕+分页回执），SDK `PluginContext` 查询方法组配套 `QueryLocalWorkSets`。线级新增 RPC 本身非破坏（旧插件不调用、形态零变化），但按契约 19 先例裁定为破坏性分界升版：兼容矩阵维持硬边界、不留 19-20 混装载状态——主程序 `minSupportedContractVersion` 同步升 20（v19 及以下插件包在新宿主加载期拒载并提示升级，捆绑包随之重建）。
- 21 — 任务创建流新增子行批次块 children_batch（CreateChunk oneof 第六变体，载荷 `TaskChildrenBatch`{plugin_task_id, items, last}）：大批次创建时父块 children 置空、子行拆多块发射，加法式、仅流式 mode 合法（批量 mode 流上出现即协议违规、宿主按 error 收流）、聚合按父 ID `plugin_task_id` 指称（不依赖块位置；task 块 children 内联在两种 mode 下继续有效，同一父内联与批次混用=都计入该父；四条不变量入 proto 契约注释（不变量④收尾语义后经同代修订，见条末修订记录））；SDK `TaskCreateResult` 配套条目形态流产物（`StreamItemsResult`/`CreateStreamItem`，旧「纯应答 channel」形态保留兼容）。加 oneof 变体向前兼容（旧插件不发该块线形态零变化），作为分帧新能力标识升版——主程序 `minSupportedContractVersion` 维持 20（既有插件混装载不受影响）；声明契约 21 的插件包对 current<21 的旧宿主仍在加载期被拒。同代修订记录（2026-10-30，大选择集创建链决策4=统一回滚）：不变量④由「error 收流时已到子行与父行保留（部分完成语义）」修订为「未收批统一回滚」——流结束时已开批父任务未收到 last=true 末批声明（流异常中断〔插件死亡/通道断〕、显式取消提前收流、error 收流一律同路径），宿主删除该父任务及已落库子行，显式取消仅终态文案区分；收批（last=true 已到）为原子提交点、其后不回滚。纯行为语义修订、wire 协议零变化（无消息结构与字段变更），故契约版本号不升。
- 22 — subtitle 存储角色与资源类型注册表投影查询：contract 包新增 `StoreTypeSubtitle` 常量（字幕轨角色：video 规约的可选轨、多语言字幕多例——语言维度由文件名承载，规约无语言字段）；LibraryQuery 线级新增 `ListResourceTypes` RPC（资源类型注册表投影，沿 ListSites 投影先例：内置 6 类+插件运行时注册的自定义类型，类型规约〔结构角色与必含/数量界、展示主体优先级链、各角色文件标准〕一并下发，插件一次拉取缓存消费），SDK `PluginContext` 查询方法组配套 `ListResourceTypes`。线级新增、纯加法（旧插件不调用、形态零变化）——主程序 `minSupportedContractVersion` 维持 20（既有插件混装载不受影响）；声明契约 22 的插件包对 current<22 的旧宿主仍在加载期被拒。
- 23 — 作品集声明面开放站点侧元数据：`TaskWorkSetDTO` 加五个可选字段——`siteAuthorId`(4)/`siteWorkSetDescription`(5)/`siteUploadTime`(6)/`siteUpdateTime`(7)/`coverSiteWorkId`(8)，语义=站点作者标识/站点简介/站点侧上传时间/站点侧更新时间（毫秒时间戳）/封面作品（集内某件成员的站点作品标识）；全部 optional：不填=不写该列、填空串=清空（时间填 0=清空），作为「作品集站点侧元数据声明面已开放」的能力标识。加字段向前兼容（旧插件不填、线形态零变化），作为该能力标识升版——主程序 `minSupportedContractVersion` 维持 20（既有插件混装载不受影响）；声明契约 23 的插件包对 current<23 的旧宿主仍在加载期被拒。
- 24 — 取消信号送进插件处理器：SDK `dto.WorkFetcher` 五方法（`Create`/`CreateWorkInfo`/`Retry`/`Pause`/`Stop`）与 Create 可选心跳接口 `HeartbeatCreateFetcher.CreateWithHeartbeat` 各加 `context.Context` 首参，SDK 服务端将调用上下文透传给插件处理器——宿主放弃等待（超时或主动取消）时取消信号随本次调用到达插件，插件据此中断手头的活（此前五个处理器拿不到调用上下文，主程序超时放弃后插件照旧跑完；`Start`/`Resume` 原本即带 ctx，行为不变）。线上协议不变（proto 消息与流形态零改动）。SDK 接口签名更换属源码级破坏（旧编译插件不复用、须随新签名重编）——与第 9、10、12 代同派（源码级破坏即升版并同步上移最低支持），并承第 19、20 代先例立硬边界、不留 20-23 混装载状态：主程序 `minSupportedContractVersion` 同步升 24（声明 23 及以下的插件包在新主程序加载期被拒载并提示升级，捆绑包随之重建）。
- 25 — 新增 HostService.SubmitTasks 客户端流与可选提交接口，所有流式父任务必须提供 PluginTaskId。线级新增，行为不兼容，最低契约升至 25。旧插件须升级，新插件在旧宿主拒载。
- 26 — 作品取流与作品信息的调用顺序（契约 26）：宿主先调 Start 或 Resume 取资源流，全部流写满并关闭后，再以本次 RPC 自己的有效调用上下文调 CreateWorkInfo 获取完整作品元数据——插件不得依赖已结束的取流上下文，须能在取流完成后仅凭任务载荷返回非空 Work、与任务一致的站点侧作品身份与非空作品名。CreateWorkInfo 的应答是作品元数据入库的唯一来源，Start/Resume 的 WorkResponse 仅为附带应答，不替代完整元数据；声明 ≤25 的插件不支持该顺序，主程序 minSupportedContractVersion 同步升 26（硬边界，不留 25-26 混装载，旧代拒载并提示升级，捆绑包随之重建）；同代（26）违规应答（空作品、身份不符、必填字段缺失）按插件错误终止任务，不改用取流应答、不在取流前提前保存作品信息。线上协议与 DTO 线形态不变，属调用顺序与应答语义的行为契约。
<!-- contract-history:end -->

**填法（注意：手填，不自动跟随）**：插件作者须把 SDK 的 `ContractVersion` 常量（`github.com/lvfeng-z/library-squirrel-sdk/transport.ContractVersion`）**显式写进 plugin.json 的 `contractVersion` 字段**——该字段不会随 SDK 升版自动变化，SDK bump 后漏改即被主程序按「过旧」拒载。bump（提升契约版本）只在破坏性变更或新能力族标识时由 SDK 侧发起（删/改字段、删 RPC、改 DTO 结构/RPC 签名/前端 props 契约必 bump；proto 加字段、加 RPC 通常不 bump，但当其**开启一族新能力**（宿主/插件按契约版本识别该能力是否可用，如 v7 周边写面、v13 偏好域）时作为能力标识 bump）。加 RPC 不必然 bump 意味着版本门可能拦不住「同代宿主缺某端点」的组合——运行期探测约定见 5.1「Unimplemented 降级」。

### 能力声明（能力包与可选功能）

自契约 v9 起，**顶层 `capabilities` 段已删除**——插件的能力声明都住在 `extensions` 段（用户设置项声明住根级 `settings` 段）：每个条目 = 插件对外提供的一个能力包，包内的可选项与作用域声明在包内。原先 `capabilities` 的各值各有新去向：

| 原 `capabilities` 值 | 新去向 | 说明 |
|---|---|---|
| `siteAuthorFetch` | `extensions.siteAuthorFetch` | **数组** `[{"id": "main", "name": "作者源", "sites": ["bilibili"]}]`（契约 v11 起）：一条目 = 一个拉取实例，`id` 插件内唯一、`name` 必填、`sites` 为该条目服务的站点键清单（作用域 = 归属）须非空且每项为 SDK 站点注册表内的已注册键；宿主按**条目**收窄作者拉取候选——条目 `sites` 不含本次请求站点即不成为候选。多条目可同站点（冲突时交互面按「插件名 · 条目名」显选，拉取 RPC 带条目 id 分派） |
| `workOrderQuery` | `extensions.workFetch[].options` | 包内**条目级**可选方法组，对应 `WorkOrderQuerier`（实现该接口的 workFetch 条目声明此值，如 pixiv） |
| `workSetRelationQuery` | `extensions.workFetch[].options` | 同上，对应 `WorkSetRelationQuerier` |
| （无对应旧值） | `extensions.workFetch[].urlPatterns` | 契约 v11 起 URL 监听迁清单：条目级正则模式串数组（可选；在场须非空且逐项可编译），匹配的 URL 创建任务时路由到该条目；条目级粒度与旧 `RegisterUrlListener(extensionId, …)` 一致 |
| （无对应旧值） | `extensions.workFetch[].siteKey` | 条目级可选的站点域声明，取值为自由字符串、无枚举校验（见下文「siteKey 站点域声明」） |
| `resourceTypeProvider` | **取消** | `resourceTypes` 迁入 `extensions` 段后「段存在即启用」，一把锁不再需要两把钥匙 |

`options` 的合法取值 = 内置封闭枚举（当前 `workOrderQuery`、`workSetRelationQuery`，见 `backend/plugin/extension/loader.go:64-74`）；非法值安装期与加载期均拒。**门控粒度为条目级**——（插件, 扩展点条目）粒度判定，未声明某 `options` 项的 workFetch 条目不经该条目被调用（`backend/plugin/extension/loader.go:125-146`）。

### siteKey 站点域声明（workFetch 条目级可选）

`extensions.workFetch[].siteKey` 声明该监听条目归属的**站点域**：条目级可选字段，取值为自由字符串，无枚举与格式校验，缺省即空。语义上**约定复用身份域的站点串**——即该条目所服务站点在 SDK 站点注册表中的站点键（如 `pixiv`、`bilibili`），使同一站点的不同 URL 形态归到同一站点域。

宿主在任务创建出现多个候选条目、需要用户显选时，按「站点域 + 候选组合」归组记忆用户的选择（同站点域的同组冲突不再重复询问）：同批候选声明的 `siteKey` 全部一致且非空时，以该声明值为站点域；任一条目缺省或候选间声明不一致时，退回按任务 URL 的 host 兜底判定。不写该字段完全合法——只影响站点域判定走 host 兜底，不影响 URL 监听与路由行为。

注意该声明是**入口域**语义——即该条目处理的 URL/路径域（供上文的歧义归组记忆锚定），**不是产出域声明**：它不约束插件 Create 应答实际创建任务的站点。产出侧的域语义（入口域/创建域/归属域三域模型与跨站产出准则）见 6.1「作品跨站产出」。

### interruptOnlyAfterExecution 中断通知契约声明（workFetch 条目级可选）

`extensions.workFetch[].interruptOnlyAfterExecution`（布尔，缺省 `false`）声明本条目的**中断通知契约**：该条目的全部执行前钩子——`Create`、可选带心跳的 `CreateWithHeartbeat`、`CreateWorkInfo`、`Retry` 及任务创建/重试准备——**不留下仅依赖 Pause/Stop 才可清理的资源或状态，且任务实际执行开始前的 Pause/Stop 无必需副作用**。

声明后，宿主对「本会话从未实际执行」的任务（显式开始后仍排队等待并发名额、或已暂停但未轮到执行）跳过暂停/停止的插件中断通知 RPC——批量任务树的暂停/停止不再对从未轮到执行的任务逐个发 Pause/Stop。任务一旦实际进入执行（宿主在调用执行面前经取消检查后判定），此后暂停/恢复/再次排队/确认等待期间的中断通知一律照发；执行中已打开的 HTTP reader、文件句柄、多轨资源仍完全依赖 Pause/Stop 通知清理，声明不改变它们的任何清理路径。

**声明前自审清单**（缺一不可）：
1. 执行前钩子清单完整核对——包括是否实现 `HeartbeatCreateFetcher`（`CreateWithHeartbeat` 也是执行前钩子）；
2. 各执行前钩子不打开任何长生命周期资源（文件句柄/HTTP body/网络流），不留下需要 Pause/Stop 回收的插件侧状态；
3. `Pause`/`Stop` 的资源清理路径覆盖全部执行期资源（含多轨、聚合轨道）；其清理对象均在执行开始后才产生。

**保守面**：未声明（缺省 `false`）、插件未加载、任务身份不确定、插件换版/卸载后清单变化或条目被设置 resolver 停用时，宿主一律照发通知——声明是纯增量优化，随时可安全移除或回退。查询实现 `backend/plugin/extension/loader.go`（`InterruptOnlyAfterExecution`），宿主判定 `backend/taskManager/model.go`（`shouldNotifyInterrupt`）。

顶层 `capabilities` 键在场（值恰为 `null` 亦然）即视为**未迁移**：安装时拒收、加载时跳过（校验入口 `backend/plugin/extension/loader.go:233-241`；安装闸门 `backend/plugin/service.go:345`、加载闸门 `backend/plugin/service.go:146`）。能力不单独版本化，演进由全局 `contractVersion` 兜底。

### 自定义资源类型声明（resourceTypes 段）

插件可声明**自定义资源类型**，经主程序注册进 `ResourceTypeRegistry` 后，插件 Create 即可声明该类型资源（`TaskCreateResponse.ResourceType` 填声明的类型值）。要求主程序 `contractVersion`≥3。

**声明方式**：plugin.json 的 `extensions.resourceTypes` 段（自契约 v9 起自顶层迁入 `extensions`；**段存在即启用**，不再需要 `resourceTypeProvider` 通行证）：

```jsonc
{
  "extensions": {
    "resourceTypes": [
      {
        "type": "com.example.interactiveNovel",
        "roles": [
          {"storeType": "document", "min": 1, "max": 1},
          {"storeType": "image", "min": 0, "max": 0}
        ],
        "primaryRoles": ["document"],
        "storeStandards": {                    // 可选，描述性
          "document": {"description": "剧本正文", "formats": [".md"], "generation": "derived"},
          "image":    {"description": "插图", "formats": [".jpg", ".png"], "generation": "downloaded"}
        }
      }
    ]
  }
}
```

**字段**：
- `type`：类型值，**强制反向域名前缀**（如 `com.example.xxx`），禁止裸通用词（防抢占内置名）。插件 Create 时填此值。
- `roles`：结构角色 + 基数。`storeType` 必须 ∈ 内置 8 角色（`image`/`document`/`thumbnail`/`videoTrack`/`audioTrack`/`videoMain`/`audioMain`/`subtitle`）；**插件自定义 store 角色当前不支持**（延后）。`min`=最少数量(0=可选,1=必含)，`max`=最多数量(0=不限,1=单例)。
- `primaryRoles`：展示主体优先级链，每项须在 `roles.storeType` 集合内。
- `storeStandards`（可选）：各 store 角色的文件标准声明（key=storeType），字段 `description`（角色用途说明）、`formats`（期望文件扩展名，描述性非强制）、`generation`（该角色典型 generation：`downloaded`/`derived`，可跨多种 generation 的角色留空）。**描述性信息，不做内容校验**，校验不强制其存在；与宿主侧规约结构 `entity.StoreStandard` 对齐（`backend/base/model/entity/resource_type.go:45-48`、`ResourceTypeSpec.StoreStandards` 见 `:53-57`）。该字段目前无读取点（仅内置类型的规约赋值），补齐它使插件自定义类型的规约声明完整。

**注册时强校验**（守卫严格识别不变量；坏 spec 拒绝并记日志跳过，不株连插件其他能力）：
- `type` 缺反向域名前缀 → 拒；`roles.storeType` 非 8 角色 / `min`>`max` / `primaryRoles` 不在 roles → 拒。
- 两插件声明同 `type` → 后注册者拒 + 日志告警。

**渲染/完整性自动跟随**：自定义类型注册后，前端 resourceViewer 按该类型查找插件 `resourceViewer` 渲染器（命中覆盖内置，无则降级 UnknownRenderer）；完整性按 `roles` 基数自动判定。完整规约见 `doc/resource-type-spec.md` 第七节。

### 资源渲染器契约（render.Context）

`resourceViewer` 扩展点的渲染器组件接收 `{context: render.Context}` props（运行时注入），**不是**主程序的 `WorkFullDTO`/`ResourceFullDTO`。`render.Context` 是 SDK 定义的插件渲染契约类型（`github.com/lvfeng-z/library-squirrel-sdk/dto/render`）：

- **独立断链**：初始字段集对齐主程序 `WorkFullDTO`（含 work/site/authors/tags/resource 全量），此后独立演进——主程序展示 DTO 变更不传导至 `render.Context`，破坏性变更由 `contractVersion` 保护。
- **前端引用**：插件前端组件（TS）从 `@bindings/.../library-squirrel-sdk/dto/render` 引用 `Context` 类型。Go 侧映射权威在主程序（`dto.ToRenderContext`），插件不写映射。

插件作者按 `render.Context` 结构开发渲染器，不要依赖主程序展示 DTO 的字段细节（那些会随主程序 UI 演进而变）。

### 共享枚举常量

store_type / resource_type / generation 的字符串值**单一真相源**在 SDK `contract` 子包（`github.com/lvfeng-z/library-squirrel-sdk/contract`）。插件经 SDK dto 包的常量别名引用：

- `sdkdto.StoreRoleImage`/`StoreRoleDocument`/`StoreRoleThumbnail`/`StoreRoleVideoTrack`/`StoreRoleAudioTrack`/`StoreRoleVideoMain`/`StoreRoleAudioMain`（store_type；dto 保留 StoreRole 旧名）
- `sdkdto.ResourceTypeImage`/`Video`/`Article`/`Document`/`Audio`/`Unknown`（resource_type）
- `sdkdto.GenerationDownloaded`/`GenerationDerived`（generation）

**禁止硬编码字面量**（`"image"`/`"videoTrack"`/`"downloaded"` 等）——改 SDK contract 一处即经编译期同步到所有引用点；硬编码绕过编译期保护，升级时易漂移。

## 四、插件入口

运行时插件的 `main` 函数调用 `sdkplugin.Serve`（下载型示例）：

```go
func main() {
    handler := &MyWorkFetcher{}
    browser := &MySiteBrowser{}
    sdkplugin.Serve(
        sdkplugin.WithWorkFetcher(handler),  // 作品拉取型插件：提供 WorkFetcher 实现体
        sdkplugin.WithBrowser(browser),      // 可选：提供 SiteBrowser 实现体
        sdkplugin.WithActivate(func(ctx sdkdto.PluginContext) {
            // 激活回调：只做插件自身初始化（注入 ctx、拉起自持资源）。
            // 扩展点条目与元数据住 plugin.json、URL 监听写条目级 urlPatterns，
            // 宿主激活期按清单派生注册/建索引——此处不再调用注册 API。
            // （站点行由主程序按 identity 注册表自动投影，插件无需建站）
        }),
        sdkplugin.WithShutdown(func() {
            // 可选，进程关闭前的清理
        }),
    )
}
```

- `Serve(opts...)`：全部能力以选项提供，**无必填参数**。未设置 `WithWorkFetcher` 时插件进程不注册 `WorkFetchService`，主程序侧任务相关 RPC 得到 gRPC `Unimplemented`。
- `WithWorkFetcher(handler)`：提供 `WorkFetcher` 实现体（作品下载任务生命周期，见 6.1）；**扩展点条目本身在 `extensions.workFetch` 清单里声明**（`id`/`name` 必填），宿主激活期按清单派生注册。
- `WithBrowser(browser)`：提供 SiteBrowser 实现体；条目在 `extensions.siteBrowsers` 清单里声明（`id`/`name` 必填）。契约 v11 起 `RegisterSiteBrowser` 已退役。
- `WithActivate(fn)`：回调签名 `func(ctx sdkdto.PluginContext)`，主程序握手完成后调用。用于插件自身初始化（持住 `ctx`、装配自持资源）；**扩展点注册不在此处**——注册面已声明化（契约 v11）。
- `WithShutdown(fn)`：进程关闭前回调（主程序 `UnloadPlugin` 时触发）。
- `WithSiteAuthorFetcher(id, fetcher)`：提供 `extensions.siteAuthorFetch` 中 **id** 条目的实现体（契约 v11 起可**多次调用**，一条目一次，同 id 后调覆盖）；拉取请求按条目 id 分派，未命中条目 id 得 `InvalidArgument`。单实例插件传一个条目即等价旧用法。
- `WithSettingChangeHandler(handler)`：注册设置变更处置函数，签名 `func(ctx sdkdto.PluginContext, req *sdkdto.SettingChangedRequest)`——宿主在插件设置项保存/重置落库成功后推送（`req.Source` 取 `sdkdto.SettingChangeSourceSave`/`SettingChangeSourceReset`，`req.Keys` 为变更键），插件在此自行反应（如热重载配置，见 8.2）。处置函数在 RPC goroutine 执行，须快速返回、并发安全自理；无返回值，错误自行记日志。未设置本选项时通知为空操作（契约 16）。

**工具型插件形态**（无下载功能，仅用宿主库查询 + 声明式前端扩展，如统计面板/去重扫描）：省略 `WithWorkFetcher`，在 Activate 里持住 `ctx` 即可调用库查询方法组（见 5.1）：

```go
func main() {
    sdkplugin.Serve(
        sdkplugin.WithActivate(func(ctx sdkdto.PluginContext) {
            go func() {
                resp, err := ctx.QueryWorks(&sdkdto.QueryWorksRequest{
                    SiteKey: "pixiv", Page: &sdkdto.PageRequest{Page: 1, PageSize: 50},
                })
                // ... 消费查询结果（分页/错误语义见 5.1）
                _ = resp
                _ = err
            }()
        }),
    )
}
```

> **依赖注入**：若你的 handler/browser 需要持有 `ctx` 或其他对象，用闭包捕获（参考 local-import 的 `main.go`：先 new 出 handler，再在 `WithActivate` 闭包里把 ctx 注入）。

## 五、PluginContext 完整 API

`ctx sdkdto.PluginContext` 是插件访问主程序能力的**唯一入口**，共 42 个方法（20 个通用方法 + 22 个库查询方法，后者见 5.1）：

| 分类 | 方法 | 签名 |
|---|---|---|
| 自存信息 | `GetValue` | `(key string) (*StorageValue, error)`（`StorageValue.Value` 明文 + `SchemaVersion`，见 8.3；key 不存在返回 nil） |
| | `SetValue` | `(key, value string) error` |
| | `SetValueEncrypted` | `(key, value string) error` |
| | `DeleteValue` | `(key string) error` |
| | `GetAllValues` | `() (map[string]*StorageValue, error)` |
| 用户决策偏好 | `GetPreference` | `(key string) (*PreferenceValue, bool, error)`（无记录 `(nil,false,nil)` 不报错，见 8.5） |
| | `SetPreference` | `(key string, value *PreferenceValue) error`（整值覆写） |
| | `ListMyPreferences` | `() ([]string, error)`（本插件键清单） |
| 代理解析 | `ResolveProxy` | `(explicitURL, requestURL string) (proxyURL, source string, error)`（宿主三级检测：显式 > 系统代理 > 环境变量；通常经 SDK `proxy` 包默认 Transport 间接消费，见 7.1） |
| 任务 | `CreateTask` | `(url string) (*CreateTaskResult, error)` |
| 前端通信 | `PublishToFrontend` | `(topic string, data []byte) error` |
| | `SubscribeFrontend` | `(topic string) (<-chan []byte, error)` |
| | `UnsubscribeFrontend` | `(topic string) error` |
| 库查询 | 22 个只读方法（作品 / 资源与 store / 作者 / 标签 / 作品集 / 站点 / 工作目录） | 见 5.1「宿主库查询」 |
| 路径 | `GetPluginRoot` | `(isRelative bool) string` |
| 窗口 | `GetMainWindowHandle` | `() uintptr` |
| 日志 | `Infof` / `Debugf` / `Warnf` / `Errorf` | `(template string, args ...any)` |
| | `GetLogger` | `() Logger`（可 `Named(...)` 派生子 logger） |

> **扩展点注册与 URL 监听不在此接口**（契约 v11 起已整体退役）：条目元数据住清单 `extensions`，宿主激活期按清单派生注册/建索引；插件侧只经 `sdkplugin.Serve` 的选项提供实现体（`WithWorkFetcher`/`WithBrowser`/`WithSiteAuthorFetcher`），URL 监听写在 `extensions.workFetch[].urlPatterns`。

### 5.1 宿主库查询（Tier 1 只读）

`PluginContext` 暴露 23 个库查询方法，打到宿主 `LibraryQuery` gRPC 服务（契约定义：SDK `proto/plugin.proto` 的 `service LibraryQuery`，proto 单源、dto 层别名透出），查询主程序库内**已有**的作品及周边数据——统计面板、去重扫描、跨站聚合、导出同步、元数据补全等工具型形态的数据面。查询 RPC **无需任何声明**，与 `GetValue`/`CreateTask` 等 HostService RPC 同等对待、直接调用（声明面约束的是主程序→插件方向——主程序按 `extensions` 各条目的声明决定是否调用插件的能力，见「能力声明」；插件对宿主的调用不受声明面约束。宿主对每次调用记诊断级日志——调用方插件 + 端点 + 关键参数，日志短留存不作台账）。

**端点分组**（23 个）：

| 分组 | 方法 | 说明 |
|---|---|---|
| 作品 | `GetWorkById(workId)` / `GetWorkBySiteKey(siteKey, siteWorkId)` / `QueryWorks(req)` | `QueryWorks` 过滤：site_key（精确）、作品名/作者名/标签名模糊、入库时间范围；返回 `WorkWithSite`（作品 + 归属站点） |
| 资源与 store | `ListResourcesByWorkId(workId)` | 每资源带活行 store 摘要 `ResourceInfo.stores[]`（role / store_seq / file_path / format / width / height / completed_at） |
| 作者 | `GetLocalAuthorById` / `QueryLocalAuthors`（本地轨）；`GetSiteAuthorBySiteKey` / `QuerySiteAuthors`（站点轨）；`ListAuthorsByWorkId`（作品关联） | 作品关联结果分 local / site 两轨返回；条目为**关联条目** `WorkLocalAuthorEntry`/`WorkSiteAuthorEntry`（`author` + `role_name` 关联级角色，空串=无 role）——role 不在作者实体上，实体级查询（`Get*`/`Query*`）不携带 |
| 标签 | `GetLocalTagById` / `QueryLocalTags` / `GetSiteTagBySiteKey` / `QuerySiteTags` / `ListTagsByWorkId`（与作者对称） | `ListTagsByWorkId` 条目带**关联级 namespace**（该标签在本作品关联行上的 ns，空串=无 ns）；站点标签实体查询（`GetSiteTagBySiteKey`/`QuerySiteTags`）不携带 namespace——ns 只在关联行上 |
| 作品集 | `GetWorkSetById` / `GetWorkSetBySiteKey` / `ListWorkSetsByWorkId` / `ListParentWorkSets` / `ListChildWorkSets` / `QueryLocalWorkSets(req)` | 父子导航按库内作品集行 id；`QueryLocalWorkSets` 为库内作品集名全集分页（集名互证索引拉全用：条目 name=site_work_set_name 缺省回退 nick_name，两名皆空的行不出条目——total 仍为总行数，条目数可能略少） |
| 站点 | `ListSites()` | identity 注册表投影全集，只读 |
| 资源类型 | `ListResourceTypes()` | 资源类型注册表投影全集（内置 6 类 + 插件运行时注册的自定义类型），类型规约（结构角色与必含/数量界、展示主体优先级链、各角色文件标准）一并下发；一次拉取缓存消费 |
| 工作目录 | `GetWorkDir()` | 资源库根目录绝对路径（OS 原生分隔符） |

**使用规则**：

1. **身份键优先**：跨库语义寻址一律 `(site_key, 站点侧 id)` 复合键（如 `GetWorkBySiteKey("pixiv", "128937464")`）。消息内各 int64 id 是库内行 id，仅作**会话内不透明句柄**（Get 结果携带 → `List*` 导航链路使用），不构成跨会话稳定标识。站点侧作者/标签/作品集同理（`GetSiteAuthorBySiteKey(siteKey, siteAuthorId)` 等）。
2. **分页强制**：`Query*` 族（无界集合）强制分页——请求带 `PageRequest{page, page_size}`，响应带 `PageInfo{total, page, page_size}` 回执（dto 层为 gen 类型别名）。宿主钳制：`page < 1` 按 1、`page_size` 缺省 20、**上限 200**（超限截到 200），实际生效值以 `PageInfo` 回执为准。按归属锚定的完整关联（`List*ByWorkId` 族、作品集父子导航——语义即全集，体量由归属上界锚定）与注册表投影（`ListSites` 站点键只增不改；`ListResourceTypes` 资源类型=内置 6 类+插件运行时注册的自定义类型——均个位数级）不分页。
3. **重查询节制（指导原则）**：主程序数据库连接池 `MaxOpenConns=1`（SQLite 单写者），插件查询与主程序 UI/任务操作**共享同一连接**——重查询会阻塞用户界面。优先用过滤条件收窄结果集，避免「大页 + 全量翻页遍历」形态；扫描类需求先取 `PageInfo.total` 估算规模再定策略。
4. **软删/活行语义**：查询**默认只返回活数据**——软删作品/store 不出现在任何结果，`resource_store` 关联按活行过滤（软删残留不现役）。无 IncludeDeleted 通道（插件无消费死行的合法场景）。
5. **未命中语义**：`Get*` 族未命中返回 gRPC `NotFound`；`Query*` 族的 `site_key` 是过滤条件而非寻址——site_key 未命中注册表返回**空集**（不报错）。
6. **relPath 正斜杠纪律**：`StoreInfo.file_path` 是 workDir 相对路径（relPath 域），分隔符**恒为正斜杠**（与库内存储一致）。Windows 插件拼 OS 路径自行 `filepath.Join(workDir, filePath)` 现场转换，禁止把反斜杠版本回存或作为比较键。
7. **文件访问边界（「给位置」档）**：查询 API 给位置不给内容——结果携带 `file_path`，配合 `GetWorkDir` 可定位库内文件。当前信任模型下插件是可信子进程：拿到位置物理上可自读、可直写库内文件——**API 永不提供写入口 ≠ 物理防住**。绕过主程序直写库内文件会破坏一致性（fsmonitor 对账、软删状态、路径/命名规约），后果自负；需要写入时走既有业务流（任务管线 `CreateTask`）。
8. **Unimplemented 降级约定**：加 RPC 不必然 bump contractVersion（通则见「契约版本协商」），版本门可能拦不住「同代宿主缺某查询端点」的组合——典型如用新 SDK 编译、manifest 手动声明低契约版本的插件运行在旧宿主上（v13 偏好域三 RPC 对契约 12 宿主即此形态）。调用宿主未实现的查询端点得到 gRPC `Unimplemented`，应作为「宿主过旧、无此查询能力」的探测信号**优雅降级**（隐藏依赖该端点的功能 / 提示升级主程序），禁止当作数据错误或无限重试。跨代组合（插件声明 > 宿主 current）在加载期即被拒，不会进入运行期。

**已知边界（如实记录）**：

- `StoreInfo.size`（文件字节数）当前宿主恒缺省——`persistent_store` 无字节列，字段为契约留位；需要体积信息时插件可对 `file_path` 自行 `os.Stat`。
- `QueryWorks` 作者名过滤匹配 `author_name`（本地/站点两轨任一命中即匹配）；站点轨的 `fixed_author_name`（排序固定名）**未纳入**匹配域。
- 安装门禁要求 manifest 至少声明一个扩展（workFetch / siteBrowsers / frontendExtensions / siteAuthorFetch 任一非空，`backend/plugin/service.go:329-330`）——纯查询无任何扩展声明的插件**不可安装**；工具型插件至少声明一个前端扩展（如惰性 view）。已安装后，子进程启动判据是**入口文件在场**（有 `entryFile` 即运行时插件，含仅查询+view 的工具型形态），与扩展声明解耦。
- 任务历史不在查询面（任务域刚完成表拆分、查询语义未稳定，留待需求）。
- 库查询是 Tier 1 只读面：写库数据接口（Tier 2）未开放——仅有准入判据无实现；作品及周边数据的写入走任务管线声明面（`WorkResponse` 周边 DTO，统一矩阵见 6.1「作品及周边数据写面契约」），不经库查询面。host→插件事件推送方向留位未做，不得在插件中假设可用。

### 5.2 调用超时与取消

主程序与插件之间每个 RPC 调用的「等多久没有回应就算失败、放弃等待之后对方怎么办」，集中定义在 SDK `liveness` 包（`liveness/timeout_policy.go`：八类时限 + 两张按 gRPC 方法全名的归类表，覆盖两个方向全部 53 个调用）。**插件作者两侧都不用自己写超时代码**，但要知道两侧的行为边界。

**插件 → 主程序（本节全部 `PluginContext` 方法）**：SDK 在插件回拨主程序的连接上挂了一个一问一答式调用的拦截器（`liveness.HostDialOptions()`，生产接线点＝`transport/plugin_server.go` 激活处理器里对宿主服务的拨号），按归类表自动给每次调用套默认时限——`PluginContext` 的方法签名不变，插件作者无感知。拦截器规则三条：

1. 只管 SDK 自己定义的服务（方法全名以 `/plugins.` 开头）；go-plugin 自身的内部服务在另一包下，不受影响。
2. 到归类表查时限；表里写「不设」的不动，**表外方法（未归类的新调用）同样不动**——新增 RPC 调用必须先进归类表，否则 SDK 守卫用例失败（这是「时限从哪来看不出来」的补偿闸门，新增调用不归类＝测试期被拦）。
3. 调用方上下文已带更早的截止时间则尊重调用方（只收紧、不放宽）。

与插件作者相关的类别与时限（生产取值，定义与理由见 `liveness/timeout_policy.go` 注释）：

| 类别 | 时限 | 覆盖 |
| --- | --- | --- |
| 快速查询与配置 | 10 秒 | 设置读写、偏好、库查询、取插件根目录、推消息与退订（34 个） |
| 前置决议 | 1 秒 | 代理解析（失败即降级，见 7.1） |
| 日志上报 | 1 秒，失败后 5 秒冷却 | 每条日志一次调用 |
| 建任务 | 不设 | `CreateTask`——同步覆盖本地导入工作台整条创建流（实测 310 秒到 38 分钟），判活由主程序侧任务创建流的空闲窗承担 |
| 订阅前端事件 | 不设 | `SubscribeFrontend` 长连接，由退订或取消结束 |

- **日志冷却语义**：主程序无响应时第一条日志 1 秒内返回；失败后 5 秒冷却期内的日志调用**立即返回并丢弃**（不再发请求），期满后下一次调用恢复正常发送。日志上报失败不写错误输出——发布版没有控制台，超时即丢（不拖住插件）。
- **超时错误的形态**：gRPC `DeadlineExceeded`。应作为「宿主未按时应答」处理（降级 / 报错给用户），不要无限重试。

**主程序 → 插件（你实现的处理器）**：主程序侧逐调用点套时限（不挂拦截器），与插件作者相关的取值：

- **激活 30 秒**：`WithActivate` 回调里的初始化挂死时，主程序按时终止插件进程，「插件」页提示「插件激活超时（30 秒内未完成初始化），插件进程已终止」——激活回调里别做分钟级的重活。
- 生成作品信息、重试、暂停、停止、查原站顺序、查父集关系、站点浏览器打开与关闭：同为 30 秒（有业务等待类）。
- 关停与设置变更通知：5 秒、尽力而为（超时不算失败、放弃即可）。
- 任务创建流、开始、续传、作者拉取流：不设总时限，按空闲窗判活（两次收到数据间隔 60 秒超窗即判无响应；等待期心跳保活见 6.1「流等待期心跳」）。

**取消信号（ctx 语义，契约 24 起）**：宿主放弃等待（超时或主动取消）时，取消信号随本次调用到达插件——`WorkFetcher` 的 `Create`/`CreateWorkInfo`/`Retry`/`Pause`/`Stop` 与 `HeartbeatCreateFetcher.CreateWithHeartbeat` 各以 `context.Context` 为首参（`Start`/`Resume` 原本即带），SDK 服务端把调用上下文透传给处理器。**长流程等待点应监听 ctx 并尽快收尾返回**（`select` / `ctx.Done()`；先例＝本地导入任务创建流里的文件核对循环）。反方向同理：插件调 `PluginContext` 超时放弃后，主程序处理器侧为这次调用干的活也随调用上下文取消——两边都不留「对方已放弃、我还在跑」的孤儿工作。

时限数值与类别的唯一源是 `liveness/timeout_policy.go`（全部时长经包级变量持有，测试可整体缩短注入）。

## 六、扩展点

### 6.1 WorkFetcher（清单声明 · 激活期派生注册）

处理资源下载任务完整生命周期,实现 7 个方法:

```go
type WorkFetcher interface {
    Create(ctx context.Context, url string) (*TaskCreateResult, error)
    CreateWorkInfo(ctx context.Context, task *TaskDTO) (*WorkResponse, error)
    Start(ctx context.Context, task *TaskDTO, storeRoles []string) ([]*StoreSpec, *WorkResponse, error)
    Retry(ctx context.Context, task *TaskDTO) (*WorkResponse, error)
    Pause(ctx context.Context, param *TaskResParam) error
    Stop(ctx context.Context, param *TaskResParam) error
    Resume(ctx context.Context, param *TaskResumeParam) ([]*StoreSpec, *WorkResponse, error)
}
```

> 契约 24 起 `Create`/`CreateWorkInfo`/`Retry`/`Pause`/`Stop` 均以 `context.Context` 为首参（`Start`/`Resume` 原本即带）——ctx 为调用上下文，宿主放弃等待（超时或主动取消）时随之取消，长流程等待点应监听并尽快收尾（两侧时限与取消的完整说明见 5.2「调用超时与取消」）。

- `Create`:解析 URL,返回任务信息。返回值用 `sdkdto.BatchResult(...)` 或 `sdkdto.StreamResult(...)` 构造(批量/流式)。可在响应中声明 `InvolvedRoles`(任务涉及的 store_type 集合,见下「创建期声明涉及板块」)。
- `CreateWorkInfo`:抓取作品元数据(标题/作者/标签等)。
- `Start`:首次或重下执行。`storeRoles` 为本次所选 store_type 子集(空=全量),据此选择性产出,避免生成被丢弃的 store。返回 StoreSpec 集合 + WorkResponse。
- `Retry`:重下执行(通常委托 Start)。
- `Pause`/`Stop`:任务级控制。应关闭 reader 上游连接(HTTP body / 文件句柄),使在途读取尽快返回。
- `Resume`:按 StreamOffsets 续传未完成 downloaded 轨;derived 轨未完成时由主程序另行调 Start 整轨重产。
  **满轨裁决是插件兼容职责**:`StreamOffsets` 携带主程序磁盘暂存中全部未提交 downloaded 轨的已落盘偏移,**可能已达该轨完整大小**——多轨并发下小轨先写满、等待其余轨道一起提交是常态,而本地偏移与来源现值的比对只有插件(站点兼容层)能做。对每条偏移,插件须与来源侧确认轨道状态并按下表表达:
  | 来源侧状态 | 插件返回 | 主程序行为 |
  | --- | --- | --- |
  | 来源现值 == 偏移(轨道已完整) | `Size`=偏移、立即 EOF 流的 spec,或**空过**(不返回该轨) | 续传打开即写满完成(零网络传输)/ 经 Start 重产覆盖 |
  | 来源现值 ≠ 偏移(内容变更,暂存为旧版残留) | 以来源现值为 `Size` 的完整流 spec | 按声明大小截断整轨重下 |
  | 来源现值不可知(如 416 响应缺 Content-Range) | 空过 | 经 Start 重产覆盖 |
  典型实现:来源为 HTTP 且按 Range 续传时,满偏移的 `Range: bytes=<offset>-` 请求会收到 416,其 `Content-Range: bytes */N` 头即来源现值 N——`N==offset` 判满、`N<offset` 判陈旧重发无 Range 全量请求、头缺失空过。

#### Create 返回的任务结构契约(重要)

`Create` 返回 `*TaskCreateResult`,内含一串 `*TaskCreateResponse`(`sdkdto.BatchResult([...])` 批量 / `sdkdto.StreamResult(ch)` 流式二选一)。**每个 `TaskCreateResponse` 是一个自洽的工作单元**,主程序按其 `Children` 是否为空落盘:

| 响应结构 | 落盘任务 | 计入 AddedQuantity |
|---|---|---|
| **无 Children**(独立 leaf) | 1 个任务:pid=0、HasChild=false | 1 |
| **有 Children**(任务组) | 1 个 parent(HasChild=true、pid=0)+ 每个 child(pid=parent.id、HasChild=false) | len(Children)(parent 容器不计) |

- **不折叠**:即便 `Children` 只有 1 个,也建 parent+1child(2 任务),不把单 child 提升为 leaf。parent 是"作品/目录"容器、child 是"可下载单元",语义不同。
- **字段落位**:parent 容器只取 `TaskName`/`Url`/`SiteKey`/`InvolvedRoles`/`ResourceType`(不带 `SiteWorkId`/`PluginData`);leaf 与 child 取全部身份字段(含 `SiteWorkId`/`PluginData`)。`SiteKey` 必填(用 `identity.*` 常量,见「十九、站点注册与站点身份」)——缺失则该响应被跳过(不入库);child 自契约 19 起可自带 `siteKey` 声明子行归属域(空=继承 parent 的键,见下「作品跨站产出」)。`SiteName` 不参与身份判定(主程序忽略,可不填)。
- **流式合并(stream 专属)**:一个超大 work 可拆成多个响应流式发,**复用同一 `PluginTaskId`**——主程序把同 `PluginTaskId` 的连续响应合并到同一 parent(children 累加、不重复建 parent)。`PluginTaskId` 是插件稳定的 work 标识;**勿用 `TaskName` 当合并键**(展示名易重复,且 local 一次导入内 `TaskName` 恒定,用它会误把不同目录焊成一个 work)。批量(array)路径不合并,每个响应须自洽。流式适合"work 数量多想渐进反馈"或"单 work 巨大需拆分"的场景(如本地导入含大量文件的目录)。

四例:

| 场景 | 交付 | 响应结构 | 落盘 | 计数 |
|---|---|---|---|---|
| 本地单文件导入 | stream,1 响应 | 独立 leaf(无 Children) | 1 leaf | 1 |
| 本地目录 5 文件 | stream,1 响应 | 任务组 Children=[5] | 1 parent + 5 child | 5 |
| pixiv 单图作品 | array,1 响应 | 任务组 Children=[1] | 1 parent + 1 child | 1 |
| pixiv 5 图作品 | array,1 响应 | 任务组 Children=[5] | 1 parent + 5 child | 5 |

> 站点类插件(如 pixiv)始终发任务组(作品概念,单图也是 Children=[1]);本地单文件发独立 leaf。这是**插件编码的选择**,主程序规则统一(尊重编码、不替它折叠)。一次 `Create` 可返回多个响应(如本地选多个目录),每个独立按上表落盘。

#### 作品跨站产出（三域模型与准入准则）

「跨站产出」指插件在入口域之外的站点创建作品任务（如本地导入把存量的站点下载物归位到原站）。涉及三个「域」概念，分工如下：

| 域 | 载体 | 语义 |
|---|---|---|
| **入口域** | 清单 `workFetch[].siteKey` 声明（条目声明的站点域，见「siteKey 站点域声明」） | 该条目处理的 URL/路径域——歧义记忆锚定用，不约束产出 |
| **创建域** | 应答 `SiteKey`（父行键；无 Children 时即 leaf 自身键） | 本响应任务行的落库站点（父批次整体建在哪个站） |
| **归属域** | 子行键 `TaskCreateChildResponse.SiteKey`（契约 19；空=继承父键）/ leaf 的应答键 | 子任务作品身份实际落库的站点 |

- **默认规约：归属域与入口域一致**——一个条目产出的任务归属其入口域站点，是常态形态；三域同键时宿主零干预、零留痕。
- **跨站产出准入三准则**（声明归属域 ≠ 入口域前，逐条自问，任一不满足即不该跨站）：
  1. **证据在导入物自身**：归属判定依据须是站点侧命名形态等**权威身份证据**（URL/文件名中的站点侧 ID 形态、元数据内嵌的来源标识）——由被转述的文件自证，而不是插件替站点做主（推断/猜测不构成证据）。
  2. **真实身份准入**：只承认站点侧真实身份——本地造的 ID（无站点侧对应物的自编号）恒落 `local`，不得伪装成站点域键。
  3. **明确用户价值**：跨站产出须服务可陈述的用户目的（如存量归位——把散落本地的既有下载物按真实归属并回原站作品，配合库内合并去重），不为跨而跨。
- **聚合器类多域产出走入口级多条目**：一个插件天然服务多个站点时，按站点拆分多个 `workFetch` 条目（各声明自己的 `siteKey` 与 `urlPatterns`），而不是单条目内混合产出多域任务——入口域锚定与歧义记忆都以条目为单位，条目内分裂会绕过这些机制。
- **跨站产出留痕告知**：宿主在任务创建链落两道 Info 级审计日志（不建表不建 UI）——①应答级：应答创建域 ≠ 条目声明入口域时记「插件条目产出非入口域站点任务」；②子行级：子行归属域 ≠ 父行创建域时记「批次内子任务归属非创建域站点」。插件按上述准则准入后照常产出即可，日志属宿主侧留痕（排查「这批任务为什么建在别的站」的第一现场）。

#### 创建期声明涉及板块(InvolvedRoles)

`Create` 返回的 `TaskCreateResponse`(及子任务 `TaskCreateChildResponse`)可声明本任务涉及的 store_type 集合 `InvolvedRoles`(universe),供主程序与前端按任务感知:

- **声明 = hint,Start 产出 = truth**:`InvolvedRoles` 用于前端重执行 UI 只展示该任务涉及的板块、以及主程序首跑默认请求集;主程序挂载以插件 `Start` 实际产出的 StoreSpec 为准,**不据 universe 拒绝超出声明的 spec**(创建期声明不全时仍健壮)。
- **空/nil = 未确定(default)**:创建期信息不足以判定时留空,执行期插件按全量(空 storeRoles)自决产出;前端对 default 任务展示兜底集。
- **声明时机**:能据 URL 即定则定(如纯图片站点恒为 `[image]`,可省去无意义的缩略图派生请求);需深度元数据才能定则留空走 default。

例:纯图片站点 `Create` 声明 `InvolvedRoles=[image]` → 首跑 Start 请求集仅 `[image]`,不触发缩略图派生轨;重执行 UI 仅显示「图片」一项。

#### 声明资源类型(ResourceType,必填)

`TaskCreateResponse` / `TaskCreateChildResponse` 的 `ResourceType` 字段**必须声明**内置值之一(`sdkdto.ResourceTypeImage`/`Video`/`Article`/`Document`/`Audio`/`Unknown`)或插件经 `resourceTypes` 段注册的自定义类型。主程序**严格识别,不推断、不兜底**:

- `ResourceType` 空 / 未注册值 → 写入路径抛错(任务创建/执行失败)
- `StoreSpec.Role` 非 `image`/`document`/`thumbnail`/`videoTrack`/`audioTrack`/`videoMain`/`audioMain`/`subtitle` 八角色 → 抛错
- `unknown` 是合法显式值(插件确实无法分类时声明),不报错

资源类型决定 store 角色组合(结构规约)+ 展示主体优先级 + 文件标准。完整规约见 **`doc/resource-type-spec.md`**。例:图片资源声明 `ResourceType: sdkdto.ResourceTypeImage`,Start 产出 `Role: sdkdto.StoreRoleImage`(+ 可选 `StoreRoleThumbnail`)。**禁止硬编码字面量**——store_type/resource_type/generation 一律用 SDK dto 常量(`sdkdto.StoreRole*`/`ResourceType*`/`Generation*`，真相源在 SDK `contract` 子包)，改一处即处处同步;硬编码绕过编译期保护，升级时易漂移（见「共享枚举常量」）。

#### StoreSpec(资源产出声明)

```go
type StoreSpec struct {
    Role        string        // store_type: image | document | thumbnail | videoTrack | audioTrack | videoMain | audioMain | subtitle
    Generation  string        // downloaded(流式可续传) | derived(一次性派生)
    ReadCloser  io.ReadCloser // 资源数据流,调用方负责 Close
    Format      string        // 文件扩展名
    Size        int64         // 完整资源大小;-1 未知
    SuggestName string        // 插件建议文件名
    Continuable *bool         // 是否支持续传(derived 恒为 false)
    ResumeWriteOffset *int64  // 续传写入偏移(仅 Resume);nil=信任主程序磁盘 stat
    ExpectedSha256 *string    // 来源侧声明的期望 SHA256(内容完整性校验);nil=不校验
}
```

- `downloaded`:流式下载资源(主图/视频轨),支持断点续传。
- `derived`:一次性派生产物(缩略图),整轨产出不可续传,ReadCloser 常用 `io.NopCloser(bytes.NewReader(payload))`。
- **`Format` 前导点约定**:扩展名(如 `.mp4`、`.jpg`、`.md`)。主程序 `resolveStorePath` 经 `normalizeExt` 统一补前导点(不带点会自动补),**带不带点都正确**,建议带点(与 ResourceType 文件标准一致)。命名规约(库内落盘 `store/work/{桶段}/{site_key}_{siteWorkId 派生段}/{role}_{seq 三位零填充}.<ext>`,桶段=复合键 SHA256 前 2 位 hex,恒带 role_seq、thumbnail 普通 role 无特例,派生函数为本 SDK `storepath` 包)详见 `doc/store-naming-convention.md`。
- **`ExpectedSha256` 声明期望哈希(可选)**:插件在 Start/Resume 产出 spec 时声明来源侧的期望 SHA256(十六进制字符串,比对大小写不敏感)。主程序**照单消费、不以本地计算替代声明源**——下载流边写边算实测哈希,暂存写满(EOF 完整性校验通过)后与声明值比对:空(`nil`)=不校验(未声明插件零负担天然兼容);不符=任务失败,报「资源完整性校验失败（<role>）：来源声明的哈希与下载内容不符」,暂存保留供诊断(重试重下覆盖)。声明值应取自来源站点的权威元数据(如 API 返回的文件哈希),不要由插件对下载流自行预计算——预计算与主程序实测同源,校验无增量价值。
- **specs 顺序确定性(重要)**:同 role 内的 `store_seq` 由主程序按 Start/Resume 返回的 specs 顺序分配(spec 在同 role 内的出现序即 store_seq 序)。插件必须保证**同 role 的 specs 相对顺序跨 Start/Resume/重试稳定**(站点内容更新导致轨道增/删除外)——该顺序即落盘文件名(`role_seq`)与续传配对(`StreamOffsets` 按 role+store_seq 匹配)的身份依据:顺序漂移=文件名漂移=引用断裂,已落盘文件与续传偏移会对不上新序的 spec。保证手法:specs 列表由稳定的源顺序(如站点 API 返回序)构建,不要用 map 遍历等无序来源拼装。

#### 流等待期心跳（契约 14）

插件的流式 RPC（`Create`/`Start`/`Resume`）在 handler 执行期不发任何块——宿主在首块（`Create`）或首响应（`Start`/`Resume`）到达之前只能按空闲判活（`liveness.ReaderIdleTimeout`，60 秒；按次接收起算，数据到达即重置）。handler 内的长等待（等用户在弹窗作答、串行的外部请求、重试/退避循环）若静默超过该窗，流会被宿主判为无响应而终止。**流等待期心跳**＝插件在这类等待里周期向当前流发送的保活块（proto `Heartbeat` 消息，不带载荷）；每块到达即重置宿主的空闲窗，等待时长因此不再受 60 秒线级窗约束。

**心跳语义＝「本等待点有界且仍在推进」**。机制不校验插件在等什么，故**每个上报心跳的等待点必须保有自身超时**（问询弹窗有 dismiss 上限、扫码窗有二维码有效期、网络调用有 HTTP 超时）——这是约定级约束：在永不收口的等待里上报心跳，会让宿主对全部插件失效 hang 检测（表现为「创建中」通知长期滞留）。等待点自身超时仍是唯一的收口兜底，不因上报心跳而放宽。

两条接入通道：

- **`Create`（可选接口）**：`Create` 的长等待点要同时上报心跳时，经可选接口接入——在 `WorkFetcher` 之外实现 `dto.HeartbeatCreateFetcher`（`dto/work_fetch.go`：在 `WorkFetcher` 之上加 `CreateWithHeartbeat(ctx context.Context, url string, reporter dto.HeartbeatReporter)`，ctx 首参语义同 `Create`〔契约 24 随主接口同步加〕），SDK 服务端调用它时把上报器传入。未实现该接口的插件照旧走 `Create`，行为零变化。
- **`Start`/`Resume`（ctx 取用）**：两者 handler 签名已带 ctx，上报器经 ctx 注入，插件在 handler 内调 `dto.HeartbeatFromContext(ctx)` 取用（`dto/heartbeat.go`；未注入路径返回空实现 `dto.NoopHeartbeat`，无需判空）。接入粒度＝每次 RPC 调用，上报器随调用到达、按流程独立，同插件并发多条流互不干扰。

上报器（`dto.HeartbeatReporter`，方法 `Heartbeat()`）的要点：

- **生命周期由 SDK 管理**：handler 返回后 SDK 关闭上报器，随后的结果块 / 首响应发送独占该流——插件只调用、不关闭。
- **限频 20 秒**（`liveness.HeartbeatInterval`，取 60 秒窗的 1/3）：间隔内的重复调用被静默吞掉，故消费方**可以任意 tick 频率调用**而不产生线上噪音。
- **方法并发安全**：可为单个长阻塞调用挂后台 ticker 调用它；**等待终结时须停止该 ticker**——否则 handler 余下的执行期仍在续窗（无正确性危害，但线上有虚耗）。handler 返回后的调用本就是 no-op。
- **旧宿主上自动降级**：协商到的宿主契约版本低于心跳能力版本时调用为 no-op，线形态与今日一致。插件如需据此分档（如长等待上限按宿主是否容忍心跳取值），读 `transport.HostContractVersion()`。
- **pull 数据传输期不支持**：心跳域止于 handler 执行期——`Start`/`Resume` 返回后进入的数据拉取阶段，传输停滞超过 60 秒空闲窗被宿主判为无响应是**应有的** hang 检测（数据流卡死该杀），该阶段无心跳可用、也不该用。

#### ctx 与 reader 契约(重要)

`Start`/`Resume` 的 `ctx` 是 gRPC stream context。任务暂停/停止时主程序取消该 ctx,经 gRPC stream 传播到插件,SDK 的 serveSpecsPull 据此 `Close` reader 中断在途读取。插件 reader 必须满足:

1. **`reader.Close()` 可中断阻塞中的 `Read`**。`*http.Response.Body`、`*os.File` 等合规 reader 天然满足;自定义 reader 需保证。
2. **reader 不要跨 RPC 复用**。每次 Start/Resume 新建 reader,不要缓存上次的 reader 在下次 Resume 复用。pull 模型下旧 serveSpecsPull goroutine 的退出与主程序命令切换不同步,跨 RPC 复用 reader 会让旧 goroutine 与新 Read 并发访问同一 reader,导致数据错位。
3. **`Size` 必须是完整资源大小**(非 Range 续传剩余字节数)。HTTP 206 的 `Content-Length` 是剩余字节数,需解析 `Content-Range: bytes start-end/total` 取 `total`,或用 `offset + Content-Length` 还原;误填剩余字节会使主程序完整性校验失效。
4. **ctx 取消后立即停止发送**。Stop 立即取消 ctx;Pause 在 setup 阶段立即取消 ctx(无在途 chunk),在 downloadLoop 阶段走优雅暂停(不取消 ctx,在途数据由主程序排空落盘),仅 drain 超时(2s)兜底时才取消 ctx。ctx 取消后插件不再发送 chunk,在途未发送的 chunk 不保证持久化,可丢弃(仅 setup/停止/兜底场景)。

#### Pause 的数据持久化边界

暂停按阶段分流:**setup 阶段(未进 downloadLoop)无在途 chunk,主程序立即取消 ctx 中断插件 RPC(快速、无损)**;**downloadLoop 阶段走优雅暂停**,不取消 ctx,置 `softPause` 标志,copyLoop 完成当前在途往返(已发起的 PullRequest 的数据照常 recv + 落盘)后退出,不再发起新 PullRequest。downloadLoop 阶段数据边界界定:

- **已持久化**:主程序 copyLoop 已 `storeWriter.Write` 的字节,等于磁盘文件大小(`os.Stat`)。Resume 从此继续。
- **常态排空(在途落盘)**:优雅暂停时已发起的 PullRequest 的数据,由 copyLoop 完成 recv + Write 落盘,磁盘 stat 天然对齐中断点,Resume 无重复下载。
- **异常超时丢失(仅兜底)**:`drainTimer`(2s)到期强制取消 ctx 时,在途未完成的 chunk 丢失(单个 ≤32K),退化为有损立即暂停,完整性由 Resume 从磁盘 stat 重下兜底,最终文件正确。

主程序以**磁盘 stat 为权威**,不依赖插件在途状态。setup 快速中断 + downloadLoop 常态无损(在途排空,stat 对齐)+ 异常兜底(2s 封顶有损),兼顾各阶段即时性与对齐。插件 Resume 逻辑不变(从 StreamOffsets 读 stat → 计算偏移 → 新建 reader)。

#### Resume 续传要点

- 主程序通过 `TaskResumeParam.StreamOffsets` 传入续传起点:`[]*StoreResumeOffset{ role, store_seq, offset }`(身份化——同 role 多 store 按 store_seq 各自独立;offset 为磁盘 stat 已落盘字节数)。单例场景可用便捷方法 `param.OffsetForRole(role)` 取首个命中;N-同 role 多 store(如 article 内嵌图)须插件自行遍历按 store_seq 精确匹配。
- downloaded 轨:据此 offset 发 Range 请求(或本地文件 Seek)从 offset 续读。
- derived 轨:不进 StreamOffsets,未完成时主程序另行 Start 整轨重产,Resume 无需产出 derived。
- 续传权威是磁盘已落盘字节数(StreamOffsets),不是 reader 内部计数——以 StreamOffsets 为准对齐。

#### 缩略图

缩略图作为 `Generation=derived` 的 StoreSpec 在 Start 里产出,而非单独接口。从作品元数据/URL 取缩略图字节包装返回;无则不产出该轨(非致命)。**`Format` 不带前导点**(如 `jpg`),主程序构建缩略图路径时自加 dot(见上 StoreSpec 的 Format 前导点约定)。

#### 取流与作品信息的调用顺序（契约 26）

宿主按 **Start（首次）/ Resume（续传）→ 写满并关闭全部流 → CreateWorkInfo** 的顺序调用：`CreateWorkInfo` 在取流结束、流上下文取消之后才发起，由这一次 RPC 自己的调用上下文携带；插件必须能仅凭任务载荷返回完整作品信息，不得依赖取流阶段的 ctx、reader 或临时内存。

- `CreateWorkInfo` 的应答是作品元数据入库的唯一来源：必须含非空 `Work`、与本任务一致的站点侧作品身份（`Work.SiteWorkId`）、非空作品名（`Work.SiteWorkName`）。周边 DTO 同样来自该应答。
- `Start`/`Resume` 的 `WorkResponse` 只是附带应答，宿主不作为入库数据源；返回空对象或简略名称均可，不得要求宿主用它提前保存作品。
- 同代（声明 `contractVersion` 26）插件返回空作品、身份不符或缺必填字段的应答，宿主按插件错误终止该任务：不改用取流应答，不在取流前提前保存作品信息。
- 声明 ≤25 的插件不支持该顺序，主程序加载期拒载（`minSupportedContractVersion = 26`）。

#### CreateWorkInfo 与作品元数据落库

`Create` 产出的作品元数据**不直接入库**,而是先序列化进 `TaskCreateResponse.PluginData`(字符串),由主程序存入 task 记录;后续主程序调用 `CreateWorkInfo(ctx, task)` 反序列化 `PluginData` 并构建 `WorkResponse` 返回——**这是元数据落库的唯一入口**。数据流:

```
Create → PluginData(含 SiteAuthors/SiteTags/UnifiedWorkInfo)序列化
       → 主程序存 task.PluginData
CreateWorkInfo(ctx, task) → 反序列化 task.PluginData
                     → 构建 WorkResponse(TaskSiteAuthorDTO/TaskSiteTagDTO)
                     → 主程序写 work/author/tag 表
```

关键 DTO 字段(**留空则该字段不入库/不前端展示**):

- `TaskSiteAuthorDTO`:`SiteAuthorID`、`AuthorName`、`Introduce`(作者简介/签名)、`Homepage`、`FixedAuthorName`、`RoleName`(关联级角色:本作品上该作者的分工,空串=无 role,直写关联行不写作者实体)、`SiteKey`(周边跨站寻址,见下「作品及周边数据写面契约」)。
- `TaskSiteTagDTO`:`SiteTagID`、`TagName`、`Description`(标签简介)、`Namespace`(关联级值:本作品上该标签的 ns,空串=无 ns,直写关联行不写 site_tag 实体行)、`SiteKey`。
- `LocalAuthorDTO`/`LocalTagDTO`:`Id`(引用既有本地行)或 `AuthorName`/`LocalTagName`(按名 find-or-create)。
- `TaskWorkSetDTO`:`SiteWorkSetId`、`WorkSetName`、`SiteKey`;契约 23 起另五个 `optional` 字段 `siteAuthorId`/`siteWorkSetDescription`/`siteUploadTime`/`siteUpdateTime`/`coverSiteWorkId`(站点作者/站点简介/站点侧上传·更新时间〔毫秒时间戳〕/封面作品)——不填=不写该列(保留库中原值)、填空串或时间填 0=清空;封面=集内某件成员的站点作品标识且「集已有封面不覆盖」;跨站引用的集不写这些字段。

**兜底原则**:作者/标签的富信息(简介/等级)获取失败时(站点风控、字段不存在等),回退基本字段(name + homepage),标记为非致命——`CreateWorkInfo` 不应因富信息缺失而整体失败。站点返回的字段名/结构务必先 curl 确认(见第十五节),勿盲猜字段名。

#### 作品及周边数据写面契约（统一矩阵）

作品及周边数据（站点/本地作者、标签、作品集）的写入面是**任务管线的声明面**：`CreateWorkInfo` 构建 `WorkResponse`（周边 DTO 集合，proto 字段 `localAuthors`/`localTags`/`siteAuthors`/`siteTags`/`workSets`），主程序 `SaveWorkInfo` 按下列统一矩阵落库（`backend/work/service.go:1204` saveWorkInfoInTx）。查询走 5.1 库查询；**删除不开放**——矩阵显式记录空档，删除归主程序 UI/回收站，插件无删除入口。

**统一心智模型**：站点域对象按复合键寻址、本站声明可建可改、跨站引用只读挂联；本地域对象按 ID 引用或按名创建、行归用户策展不可改；删除一律不开放；关联按写入来源分轨——插件来源（source=PLUGIN）窄域重建、用户来源（source=MANUAL）重拉永不触碰（见下「重拉覆盖策略」）。

| 对象 | 键寻址 | 不存在时 | 改行 | 删行 | 关联轨道 |
|---|---|---|---|---|---|
| 作品 | `(siteKey, siteWorkId)`，siteKey 由 `TaskCreateResponse.SiteKey` 声明（必填） | 复合键 upsert 创建 | 非零字段覆盖（`backend/work/service.go:1921`） | 不开放 | —（作品是各关联的主体） |
| 站点作者（本站=作品站点） | `(作品站点, siteAuthorId)` | upsert 创建 | upsert 即改 | 不开放 | 插件来源关联：SITE 作者轨窄域重建（删 source=PLUGIN 的 SITE 关联再按本次声明重建，`backend/work/service.go:1295`；重建行按声明写关联级 role，`backend/work/service.go:1298`）；用户手动挂的不动 |
| 站点标签（本站） | `(作品站点, siteTagId)` | upsert 创建 | upsert 即改（仅站点侧权威列名称/简介，`backend/siteTag/repository.go:57`） | 不开放 | 同上（`backend/work/service.go:1323`）；重建行按声明直写关联级 namespace（`backend/work/service.go:1326`）——同作品同标签多 ns 可达（e-hentai `female:tagA`+`male:tagA` 落一行 site_tag + 两条关联） |
| 站点作者/标签/作品集（跨站，DTO `siteKey` 声明站点） | `(dto.siteKey, 站点侧 ID)`；`siteKey` 缺省=作品站点 | **find-only：报错**（站点键未注册或行不存在均报错，携带站点键与站点侧 ID，`backend/work/service.go:1630`） | 不改（只挂联既有行，不写行不造行） | 不开放 | 挂进各对象既有关联轨道并落 source=PLUGIN——重拉不再声明即清理（跨站引用声明史归声明它的插件管辖，见下「重拉覆盖策略」） |
| 本地作者/本地标签 | DB ID（会话内句柄）或名称 | ID 寻址=校验存在（缺行报错）；名寻址=find-or-create（`backend/work/service.go:1671`） | **插件不可改**（行归用户策展） | 不开放 | LOCAL 关联增量追加（已存在跳过、不删历史，`backend/work/service.go:1273`）——插件与用户挂的并存 |
| 作品集（本站） | `(作品站点, siteWorkSetId)` | upsert 创建 | upsert 即改 | 不开放 | 插件来源成员关联窄域重建（删 source=PLUGIN 且本次未声明的成员关联，`backend/work/service.go:1303`）；用户挂的/物理纳入复制的不动 |

**规则明细**：

1. **站点域键即身份**：站点域行（site_author/site_tag/work_set）的身份只能来自其站点的站点侧 ID——无站点侧 ID 不造行。用户供数只有名字时按名落本地域（`LocalAuthorDTO.AuthorName`/`LocalTagDTO.LocalTagName`、`Id=0`，宿主 find-or-create）；local 站点 ID 约定注记中的 `siteTag:{标签名}`/`siteAuthor:{作者名}` 为历史形态（SDK `identity/registry.go` Local 注记），存量行不迁移，读侧按普通站点行装配展示。
2. **周边跨站寻址（proto 字段 `siteKey`，三 DTO 同语义）**：`TaskSiteAuthorDTO.SiteKey`/`TaskSiteTagDTO.SiteKey`/`TaskWorkSetDTO.SiteKey` 缺省空=作品所属站点（本站 upsert，行为不变）；非空且≠作品站点=跨站引用——宿主按站点表键解析站点（未注册键报错）、按 `(站点, 站点侧 ID)` 查既有行，命中挂联、缺行报错，**不建行不改行**。引用前建议用 5.1 `GetSiteAuthorBySiteKey`/`GetSiteTagBySiteKey`/`GetWorkSetBySiteKey` 确认行在场。该字段属契约 v7 能力（见「契约版本协商」）——宿主 `currentContractVersion` 低于 7 时，声明 v7 的插件在加载期即被拒；跨站引用是宿主统一能力，各插件按需消费。
3. **作品归属按真实性分轨**：作品行的站点键只能来自真实归属。插件解析出真实站点侧作品 ID（如文件名解析出 pixiv 页级 ID）→ 声明 `(真实站点键, 真实 ID)`，与站点下载同键合并为同一作品行；解析不出 → 落 local（`identity.Local.Key`，作品身份用内容哈希等本地造 ID）。**本地造 ID 永不进真实域**——与真实下载撞键合并会污染既有作品行。真实 ID 的解析归插件，主程序不做解析。
4. **本站声明零额外成本**：周边 DTO 全部未声明 `siteKey` 时宿主不查站点行（`partitionCrossSite` 全空快路径，`backend/work/service.go:1588`），落库行为与该字段缺省时完全一致——纯本站插件无需关心本节。
5. **声明面唯一**：周边 DTO 全部产自 `CreateWorkInfo` 应答（数据流见上一小节）；插件自管的任务数据（PluginData）中内嵌的周边声明，由插件按自管 `schemaVersion` 轴转换后走本矩阵（见「plugin_data 格式版本约定」——主程序不解析 PluginData 内容）。

**示例**：

跨站引用（作品落 pixiv 域，周边引用 bilibili 既有作者行）：

```go
resp := &sdkdto.WorkResponse{
    Work: &sdkdto.WorkDTO{ /* SiteWorkId: "12345678"，任务站点=pixiv ... */ },
    SiteAuthors: []*sdkdto.TaskSiteAuthorDTO{{
        SiteAuthorId: "42",                  // bilibili UP 主 mid（站点侧 ID）
        AuthorName:   "某UP主",               // 跨站引用不写行，富字段不落库
        SiteKey:      identity.Bilibili.Key, // ≠ 作品站点(pixiv) → find-only 挂联
    }},
}
```

真实域归属（localImport 归属分轨，插件仓 `attribution.go`）：

```go
// pixiv 原图文件名形态 {illustid}[-{hex}]?_p{页号} 与注册表约定的站点侧作品 ID 形态同构，
// 锚定全匹配解析（带前后缀的形似名不命中）
resolveWorkAttribution("12345678_p0.jpg", "")
  → {SiteKey: "pixiv", PageWorkID: "12345678_p0"} // 声明 (pixiv, 12345678_p0)——与站点下载同键合并
resolveWorkAttribution("IMG_20260101.jpg", "")
  → {SiteKey: "local",  PageWorkID: ""}            // 解析不出 → local 回退，作品身份=内容哈希
```

用户只有名字（按名落本地域，不造站点域行）：

```go
// 分类面板只收集到作者名（无站点侧 ID）——Id=0 名称模式，宿主对本地域实体 find-or-create
name := m.Name
resp.LocalAuthors = append(resp.LocalAuthors, &sdkdto.LocalAuthorDTO{AuthorName: &name})
```

**覆盖语义披露**：

- **同键双来源的资源路径撞名与覆盖**：store 落盘路径由复合键派生（`doc/store-naming-convention.md`），本地导入解析出真实键的作品与同键站点下载作品是同一作品行、资源文件落同一路径。落盘前宿主清理目标路径旧 store（含磁盘文件，`backend/persistentStore/service.go:683`、`backend/resource/replacement.go:369`）——同作品再次站点下载会替换本地导入的文件，该覆盖语义经用户裁定接受。需保留本地文件版本时，导入面板把该子树显式分类为 local 站点（压制文件名形态推断），作品即落 local 域、不与站点下载合并。
- **关联来源共存的清理边界**：同一作品集行可同时接收本站声明与跨站引用两类声明的挂联（关联行带 source 列区分写入来源）——插件来源关联的重拉清理语义见下「重拉覆盖策略」；用户来源关联（手动挂联、物理纳入复制）重拉永不触碰。

**重拉覆盖策略（重复入库同一作品）**：

重复入库（重拉）同一作品时，周边行与关联的覆盖语义按「行面只写插件独占权威字段 + 关联面权威随来源」收口：

1. **行面只写插件独占权威字段**：site_tag/site_author/work_set 行 upsert 冲突只更新站点侧权威列（`backend/siteTag/repository.go:57`、`backend/siteAuthor/repository.go`、`backend/workSet/repository.go:107`）——work_set 的冲突更新列＝名称＋契约 23 新开的四列（站点作者/简介/上传时间/更新时间，按 optional 逐列决定本次是否更新）；封面不经 upsert 列、走「集未设置封面才写」入口。用户策展列（站点↔本地桥接 local_tag_id/local_author_id、作品集改名 nick_name、浏览/使用痕迹 last_view/last_use）不在冲突更新列，重拉永不覆盖。work 行同族——用户字段（nick_name/last_view/local_author_id）依赖「插件在 `WorkResponse.Work` 不填 + 结构体 Updates 跳零值」双层约定保留（`backend/work/service.go:1981`）；插件填了用户字段即写入（写面契约约束，无代码防线）——插件不应填这三个字段。
2. **关联面权威随来源（source 列）**：三类作品关联（标签/作者/作品集成员）行带写入来源（库内 source 列：插件声明=PLUGIN / 用户手动=MANUAL，DTO 不透出、插件无感知）。重拉只窄域重建插件来源的关联——「source=PLUGIN 且本次未声明」被清理（SITE 标签轨/SITE 作者轨/作品集成员轨，`backend/work/service.go:1285`）：站点移除标签/移出合集时库自动对齐插件声明面；插件自己的跨站引用声明史也归该插件管辖（本次不再声明即清理）。LOCAL 关联（标签/作者）不走删除、维持增量追加——插件按名声明挂的与用户手动挂的并存。用户来源的关联（前端手动挂联、作品集物理纳入复制的成员关联）重拉**永不触碰**（不增不删不改）。
3. **冲突所有权**：插件再声明用户已手动挂的关联——不翻转来源（保持 MANUAL）、不重复建行，仅刷 update_time（`backend/reWorkTag/service.go:104`）；PLUGIN 关联已随窄域重建按本次声明刷新（关联级 ns/role 随重建自然更新，`backend/work/service.go:1287`）；sort_order 属用户策展不动。
4. **导出回灌**：导出包（manifest）三 Link 条目携带 `source` 字段，回灌按携带值落库（`backend/export/manifest.go:175`、`backend/import/ingest.go:1265`）；旧版导出包缺该字段反序列化得零值恰为 PLUGIN，回灌缺省天然成立。Link 条目的关联级维度（TagLink 的 namespace / AuthorLink 的 role）随关联行往返保真——旧包 `TagRecord.Namespace`（site_tag 行级字段）回灌被忽略，关联侧 ns 由 `TagLink` 承载。

本策略是写面契约「改行权限」条款在重拉场景的执行细化与关联面的来源治理——**不改契约矩阵结构与寻址语义**：改动全部在主程序库内行语义（DB 列、upsert 列集、清理域）与主程序导出包格式，SDK proto/DTO 零改动、插件声明面无新能力无破坏，策略本身不升契约版本（契约版本基线随关联级维度体系重构升至 v8，见「契约版本协商」）。

**冒领边界**：

站点键的合法性由编译期注册表校验（未注册键在任务创建与跨站引用处均报错拒绝）；站点侧 ID 的忠实性运行时不可校验，靠注册表常量附带的「站点级 ID 约定注记」+ 插件准入审查收敛（治理分层见 SDK `identity/registry.go` 包注释与第十九节）。trusted 插件本就拥有全量宿主能力（见第十七节信任模型），跨站引用字段不构成新攻击面——谎报站点键/站点侧 ID 至多造成错误关联或错误合并，与既有作品/周边声明同级风险。本地导入类插件从文件名解析真实键属**用户手动桥接自负**：文件名形似而非该作品（手工改名、非原图规格名）会产出错误键关联；插件应锚定全匹配形态解析、解析不出即回退 local，并向用户披露「形似误绑」风险。

#### plugin_data 格式版本约定

`TaskCreateResponse.PluginData` 是插件自定义的不透明字符串，主程序不解析其内容（仅原样存入 task 记录、执行时原样回传，见上一小节数据流）。插件升级后，新版本的 WorkFetcher 实现可能需要识别旧版本写入的 PluginData 格式。约定插件**自行管理 PluginData 的格式版本**：

1. **写入**：序列化 PluginData 时在 JSON 顶层带版本字段（建议命名 `schemaVersion`，整数，初值 1）。
2. **读取兜底**：反序列化后按 `schemaVersion` 分支解析；**字段缺失（旧数据）按默认旧格式（v0）兜底**，不报错。
3. **未知高版本 fail-fast**：读到高于自身支持的 `schemaVersion`（数据由更新版本插件写入；含用户从高版本回滚到低版本插件的场景）时返回明确错误（如"任务数据由更高版本插件创建，请升级插件或重建任务"），禁止尽力解析以防静默数据损坏。**此为插件自决的约定，主程序无法强制**——主程序不解析 PluginData 内容，是否实现完全由插件负责。
4. **递增时机**：`schemaVersion` 仅在 PluginData 结构**破坏性变更**（删字段/改字段语义/改类型）时递增；加可选字段不必递增（向前兼容）。
5. **责任声明**：PluginData 的格式兼容性与跨版本迁移由**插件自负**，主程序不解析、不裁决、不强制迁移。

> 与 `contractVersion`（host↔plugin 协议代际，见「契约版本协商」）和 `configSchemaVersion`（插件配置 KV 结构，见 8.3）是三个独立维度：contractVersion 管 RPC/proto 契约、configSchemaVersion 管 `plugin_storage` 配置、PluginData 的 `schemaVersion` 管 task 内部数据格式，互不耦合。

### 6.2 SiteBrowser（清单声明 · 激活期派生注册）

```go
type SiteBrowser interface {
    Open() error
    Close() error
}
```

> SiteBrowser（清单声明 `extensions.siteBrowsers`，业务功能）与 `siteBrowserList` Slot（声明式，UI 入口卡片）**是两个东西，必须同时存在**：Slot 提供点击入口，SiteBrowser 提供打开/关闭逻辑。Slot 的 `extensionId` 指向 SiteBrowser 条目的 `id`；条目 `name` 必填（管理页展示名取清单）。

### 6.3 前端扩展（声明式）

通过 `plugin.json` 的 `extensions.frontendExtensions` 声明，主程序启动时自动注册到前端。6 种 kind × 4 种 contentType 的组合见第三节。

**组件加载**（主程序前端 `useSlotSyncListener`）：
- `precompiled`：动态 `import(js)` → 调用工厂函数 `module.default(Vue, WailsRuntime)` 注入依赖。
- `vueSource`：优先用预编译缓存 `js`，否则运行时编译 `vue` 源码。
- `code`：`new Function('return ' + code)()`。
- `html`：`fetch` HTML 后作为 Vue `template`。

**预编译组件构建**：插件前端用 Vite + `componentFactoryPlugin` 构建为工厂函数（替换 `vue`/`@wailsio/runtime` import 为注入变量，`export default` 转 `return`）。**禁止 `import { X as Y }` 的 `as` 语法**（工厂插件不兼容，需别名时直接修改变量名）。

#### 6.3.1 自定义设置页（settingsPage）

插件可整页接管自己的设置面：清单根级 `settingsPage` 字段指向本插件一个 `kind=view` 的前端扩展条目 id，插件管理页的「设置」操作据此分流：

呈现形式由 `settingsPresent` 决定（内容机制 × 呈现形式两轴解耦，见下纪律矩阵）：`route`（缺省）整页路由，`dialog` 宿主弹窗壳。两种形式共用一套入口语义：

- **插件运行中 + route**：直达该页面（路由名 = 复合名 `publicId/extensionId`，与侧栏菜单跳转同一注册面）。该条目被 settingsResolver 停用（路由未注册）时提示「设置页条目已被参与度停用」，不跳转。
- **插件运行中 + dialog**：条目只入前端扩展注册表、**不注册路由**（侧栏不可见），宿主就地弹出弹窗壳（`AutoHeightDialog`，宽 `min(560px, 90vw)`、内容区高度随窗口封顶内滚），插件组件作为被动内容动态挂载（打开才挂载、关闭即卸载）；注册表无该条目（参与度停用）时提示同款停用文案，不开弹窗。
- **插件未运行**（两种形式同）：确认框「该插件的设置页面需要运行插件，是否现在运行？」，确认后宿主激活插件（幂等、信任门控内建）并分别等待路由/注册表条目就绪再进页/开弹窗。未信任插件的激活被信任门控拒绝，错误文案附「请先在插件管理中信任」指引——信任是安全授权动作，保持管理页「信任」专职入口，设置入口不做引导信任流。
- **未声明 settingsPage**：维持现状——settings 段声明的标准设置弹窗。

**声明方式**（test 插件为可运行参考，`views/settings-page.vue` 为最简 vueSource 载体）：

```json
{
  "settingsPage": "my-settings-view",
  "settingsPresent": "dialog",
  "extensions": {
    "frontendExtensions": [
      { "id": "my-settings-view", "name": "设置", "kind": "view",
        "content": { "contentType": "precompiled", "source": { "js": "views/settings.js", "css": "views/settings.css" } } }
    ]
  }
}
```

安装期校验：`settingsPage` 非空时所指条目必须存在且 `kind=view`，否则整包拒载（升级换包同样过校验链）；`settingsPresent` 取值限 `route`/`dialog`，在场而 `settingsPage` 为空、或 **dialog 呈现条目被 menu 条目引用**（菜单点开将无路由可跳）时拒载；两字段缺省（旧清单）零值兼容，走标准设置弹窗/整页路由。menu 引用无冲突仅限 route 呈现（菜单可进 + 设置可进，一页两入口）。

**机制二选一 × 形式二选一纪律（文档约定，无机制强制）**：内容机制上，插件要么**全声明式**（settings 段 + 标准设置弹窗，值经宿主设置服务存储、变更热生效通知），要么**全自定义**（settingsPage + 页面全责：内容、交互、保存逻辑全部插件自负，自写自读闭环——值经 `SetValue` 写宿主 KV 存储，不经宿主设置服务保存路径，不会触发热生效通知）。不得双轨并存：声明 settingsPage 后标准弹窗对该插件不再出现（替代式），settings 段声明形同虚设；依赖标准弹窗的插件勿声明 settingsPage。呈现形式上，自定义机制再二选一：**route 整页**（量重/多区块面板）或 **dialog 弹窗**（量小、操作简单但非纯 KV 存取——声明式装不下、整页又过重的中间态）。自定义设置页的形式只有这两种，**不得用 `kind=dialog` 前端扩展条目承载设置页**——dialog 条目是功能弹窗容器（form-ask 类问答流），不经设置入口编排，无宿主设置入口集成。

| 机制 \ 形式 | 标准弹窗（宿主代工） | 整页路由（route，缺省） | 宿主弹窗壳（dialog） |
| --- | --- | --- | --- |
| 声明式（settings 段） | ✅ 唯一组合 | — | — |
| 自定义（settingsPage） | —（替代式，不再出现） | ✅ | ✅ `settingsPresent: "dialog"` |

**两种形态的页骨架**：route 整页用 `<BaseView>` 骨架（见「组件环境」第 3 条推荐骨架，自承滚动）；dialog 弹窗内容**勿带任何页骨架**——根元素即内容容器、自然流式布局，不写 `BaseView`、不写自有 `el-scrollbar`/滚动容器（高度封顶与内滚责任在宿主弹窗壳，插件自带反而双重滚动）。bilibili 1.5.3 为 dialog 形态先例，test 插件（`views/settings-page.vue`）为最简 dialog 载体参考。

**与插件进程的通信通路**：页面组件与插件 Go 进程经既有发布/订阅消息机制（第九节）互通——插件 `ctx.PublishToFrontend(topic, data)` 向页面发布，`ctx.SubscribeFrontend(topic)` 订阅页面回传。先例为 bilibili 插件的 form-ask 问答流（`library-squirrel-plugin-bilibili/activate.go:58-66`：激活期订阅前端回传主题，goroutine 消费 channel 分发）。设置页的典型形态：页面加载时发「查询当前值」主题 → 插件订阅并回发 → 页面渲染表单 → 保存时发「保存」主题 → 插件订阅并 `SetValue` 落库。

**组件环境（六层实况）**：

1. **工厂两参**：precompiled 组件工厂签名固定 `(Vue, WailsRuntime)`——宿主只注入这两个依赖，需要什么从这两处解构，不期待第三个参数。
2. **模板 el-\* 与指令可用**：宿主全量注册 Element Plus 组件与指令（含 `v-loading`），插件模板内 `el-button`/`el-form` 等标签与指令经运行时解析命中宿主全局注册表，样式随宿主主题令牌。**勿 import Element Plus 打包自带副本**——体积翻倍且双份样式互相污染。宿主侧义务：保持全量注册（改按需引入前评估插件面）。
3. **宿主视图外壳 `<BaseView>` 可用**：宿主 `main.ts` 全局注册 `BaseView`（`app.component('BaseView', BaseView)`，注册点在 Element Plus 注册之后），插件模板写 `<BaseView>`（或 `<base-view>`）**零 import**——与 el-\* 完全同机制、同契约层（SFC 编译产物的 `resolveComponent("BaseView")` 命中宿主全局注册表）。**推荐页骨架** = `BaseView` 外壳 + 内容容器 `calc(100% - 20px)` 边距（宿主 10px 边距惯例，宽高各留 10px）+ 内部 `el-scrollbar` 承滚动（超高出宿主样式滚动条，不出原生滚动条）；`#dialog` 具名插槽用于绝对定位弹层（插槽容器 `.base-view-dialog` 已 `position: absolute`，供不参与文档流的浮层挂载）。**不采用则插件自负布局纪律**：内容高度溢出时露出原生滚动条，宿主不做兜底。**宿主版本要求**：需宿主不低于引入本注册的版本（旧宿主无此全局名，Vue 按未知标签处理——该标签解析不到、按原生标签渲染，页面骨架失效并伴随控制台告警，但不报错）。
4. **对话框壳三件可用**（`<AutoHeightDialog>`/`<StaticHeightDialog>`/`<FormDialog>`）：宿主 `main.ts` 全局注册三件（与 `BaseView` 同一注册面、同机制——插件模板零 import，`resolveComponent` 命中宿主全局注册表）。**适用面**：滚动长内容 → `AutoHeightDialog`（内容区为 el-scrollbar，高度按 `height` prop 随窗口封顶、默认 `90vh`，超高在弹窗内滚、不溢出视口）；固定高度内容容器 → `StaticHeightDialog`（内容区高度 = `height` 减 header/footer 实测高度）；表单 + 保存/取消脚手架 → `FormDialog`（`mode` 传 `'view'`/`'edit'`/`'new'` 字面量区分只读/编辑/新建，枚举定义见 `frontend/src/model/util/DialogMode.ts`；`v-model:formData` 绑表单数据对象，`#form` 插槽放表单项，footer 默认渲染保存/取消按钮并上抛 `saveButtonClicked`/`cancelButtonClicked`）。三壳均以 `state` 双向绑定控制开关：`v-model:state="某布尔 ref"`——true 开窗、false 关窗，取消按钮/遮罩/ESC 触发的关闭经双向绑定回写该 ref（宿主业务弹窗即此用法）；均带 `#header`/默认/`#footer` 三插槽。**teleport 目标 `#dialog-mount-point` 由壳内置**（宿主 `index.html` 常驻挂点、在 `#app` 之外），插件无需也不应自写 teleport。**透传 props（仅 AutoHeightDialog/StaticHeightDialog，FormDialog 未透传）**：`closeOnClickModal`/`closeOnPressEscape`/`showClose`（点遮罩关闭/ESC 关闭/右上角关闭 X），缺省不传 = 宿主默认行为（el-dialog 自身默认值）；强制应答类弹窗显式传三件 `false` 防误关。**宽度防横溢**：`width="min(固定宽, 90vw)"`（如 `min(520px, 90vw)`）——窗口压窄时宽度随视口收缩，不出原生横向滚动条。**宿主版本要求**：同 `BaseView` 条目——需宿主不低于引入本注册的版本（旧宿主无此全局名，Vue 按未知标签处理——按原生标签渲染、壳失效并伴随控制台告警，但不报错）。**Element Plus 版本耦合**：`AutoHeightDialog`/`StaticHeightDialog` 的高度计算读取 el-dialog 内部 DOM 结构（`.el-dialog__header`/`.el-dialog__footer` 类名），宿主升级 Element Plus 可能破坏该计算——与依赖 el-\* 的插件同责，随宿主升级回归。
5. **反馈方法的契约边界**：已契约通道 = `window.__PLUGIN_CTX__.globals` 的 `$message`/`$notify`/`$confirm`/`$alert` 四个；实例代理通道（options API 的 `this`、模板表达式、`getCurrentInstance().proxy`）经宿主应用 globalProperties 可达全集（`$prompt`/`$loading`/`$msgbox` 等）——属**事实可用未契约**，宿主不承诺稳定性，插件自担风险。
6. **主题令牌**：样式统一用 `var(--app-*)` 主题令牌（见 `doc/plugin-theme-tokens.md`），禁止硬编码颜色与 `var(--el-*)`，使页面自动跟随用户主题；需感知当前主题 id 时用 `window.__PLUGIN_CTX__.theme.getCurrent()`。

`BaseView` 推荐页骨架示例（precompiled SFC 模板片段，零新 import）：

```vue
<template>
  <BaseView>
    <div class="my-settings-container">  <!-- height/width: calc(100% - 20px); margin: 10px -->
      <el-scrollbar>                     <!-- 内部承滚动：超高出宿主样式滚动条 -->
        <div class="my-settings">        <!-- 卡片纵列，width 100% -->
          <!-- …页面内容… -->
        </div>
      </el-scrollbar>
    </div>
    <template #dialog>
      <!-- 绝对定位弹层挂点（可选） -->
    </template>
  </BaseView>
</template>
```

对话框壳最小示例（precompiled SFC 模板片段，零新 import；强制应答语义场景）：

```vue
<template>
  <AutoHeightDialog v-model:state="visible" width="min(520px, 90vw)"
                    :close-on-click-modal="false" :close-on-press-escape="false" :show-close="false">
    <template #header><!-- 自绘标题栏（可选） --></template>
    <!-- 内容：超高时在弹窗内滚动，高度随窗口封顶 -->
    <template #footer><!-- 底部按钮区（可选） --></template>
  </AutoHeightDialog>
</template>
```

**el-\* 版本漂移与主题耦合风险**：宿主升级 Element Plus 可能改变组件行为/样式/移除废弃组件，依赖 el-\* 的插件需随宿主升级回归；EP 样式随宿主主题体系走，宿主改主题时插件页视觉跟随变化——这是契约化的代价，换来自带副本的体积与样式冲突豁免。

**建议 precompiled**：正式设置页走 precompiled（Vite + `componentFactoryPlugin` 产物）。vueSource 为运行时 SFC 编译——无构建期类型检查与模板优化、script 经运行时求值，质量与体积有限，仅适合最简演示载体（test 插件即此形态）。

#### 6.3.2 视图保活（view 条目的 keepAlive 字段）

`kind=view` 条目的 `content` 可声明可选布尔字段 `"keepAlive": true`——声明后宿主以 keep-alive 缓存该页面组件实例：切走不卸载（触发 `onDeactivated`）、切回秒开且组件实例与全部本地状态（滚动位置/展开态/筛选态/已载数据）原样保持；缺省或不声明即现状行为（切走整树卸载）。声明是 plugin.json 单行，随时增删；旧宿主忽略未知字段，不声明保活的新旧组合双向兼容。

```jsonc
{ "id": "workbench-parse", "name": "解析视图", "kind": "view",
  "content": { "contentType": "precompiled", "source": { "js": "views/parse.js" }, "keepAlive": true } }
```

**保活生命周期契约（声明保活的 view 必须遵守；宿主无运行期强制闸门，靠本契约自律）**：

keep-alive 下切走触发 `onDeactivated` 而非 `onUnmounted`，切回触发 `onActivated`。声明保活的页面必须按以下条目迁移生命周期：

1. **document/window 级全局监听必须移入 `deactivated` 断开 / `activated` 重挂对**：挂在 document 上的 `selectionchange`、capture 阶段 `click`/`keyup` 等全局监听在保活态不随页面离开而消失——不迁移的话，你的代码将在其他页面的事件链上继续运行（行为正确性问题，不是优化项）。
2. **观察器（ResizeObserver/IntersectionObserver）`deactivated` 断开、`activated` 重挂并立即重测一次**：DOM 移出文档期间观察器静默、窗口尺寸变化不回传；切回重绑补测，避免布局判定陈旧。
3. **Wails 事件监听（`Events.On`）保持长活**：mounted 注册、unmounted 断开——不要在 deactivated 断开。长活的收益=保活期后台继续收事件（进度/完成通知在后台推进，切回即最新）。
4. **`activated` 轻对账**：切回时（首次挂载后的 activated 同样要过，逻辑须幂等）比对路由参数与当前呈现所依据的会话/上下文——不同则按首次挂载路径重建数据；相同则只做轻量刷新，不重载全量（重载即失去保活收益）。
5. **`onUnmounted` 清理保留**：作为缓存修剪（插件停用/参与度停用把条目移出保活白名单）与应用卸载时的最终清理，照常触发。

未声明 keepAlive 的页面不适用本契约（仍是 mounted/unmounted 现状语义）。

## 七、站点交互：HTTP 客户端、代理、风控与登录态

爬虫型插件（下载/抓取外部站点资源）的核心挑战在于与站点的博弈——代理环境、风控拦截、登录态。本节给出经实践验证的模式。

### 7.1 HTTP 客户端与代理

用户常处于 VPN/代理环境，插件 HTTP 客户端必须正确决策代理。**契约 v15 起代理三级检测已收归宿主**——插件用 SDK `proxy` 包构造出网 Transport，不自建检测：

```go
// Activate 内注入（早于任何网络请求）：proxyUrl 为插件设置透传，空 = 自动检测
proxyURL := ""
if v, _ := ctx.GetValue("proxyUrl"); v != nil {
    proxyURL = v.Value
}
sdkproxy.Configure(ctx, proxyURL, ctx.GetLogger().Named("MyAPI"))

// 出网 Transport：true 禁用连接复用（API 路径），false 启用连接池（下载路径）
client := &http.Client{Transport: sdkproxy.NewTransport(true)}
```

- **三级检测宿主承载**：显式设置（`Configure` 透传的插件设置 `proxyUrl`）> Windows 系统代理（注册表）> 环境变量（`HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`，按请求目标地址匹配）。逐请求决议、无启动期缓存——代理中途开关对下一请求即时生效。
- **为什么标准库不够**：`http.ProxyFromEnvironment` 只读环境变量、不读 Windows 系统代理（注册表 `ProxyServer`），「规则模式 VPN」（设系统代理、不设 env）下会直连被限速/拦截——宿主经注册表读取补全这一层，插件开箱即得。
- **降级链**：宿主解析不可用（RPC 失败 / 超出 1 秒超时预算 / 旧宿主 `Unimplemented`）时 SDK 自动降级为「显式 > 环境变量」，请求不因解析失败或超时而失败（首次降级打一条告警日志）。
- **宿主诊断日志只记来源标签**（`explicit`/`system`/`env`/`none`）：代理地址可含 userinfo（口令）、目标地址属插件出网行为，均不落日志——插件侧排查代理问题时以来源标签对照三级链各层配置。
- **连接复用（keep-alive）opt-in 而非默认**：某些代理（尤其 HTTP 隧道）对 keep-alive 连接发送 `Unsolicited response`，导致复用连接读到脏数据。`NewTransport(disableKeepAlives)` 两态已内置调参：API 路径（短请求、风控敏感）传 `true` 禁用 keep-alive；下载路径（大文件、重连代价高）确认代理健康后传 `false` 启用连接池（`IdleConnTimeout` 30s、`MaxIdleConnsPerHost` 4、`ResponseHeaderTimeout` 30s，降低取到被代理/CDN 单方面关闭的陈旧连接的概率）。

### 7.2 站点风控识别与应对

站点对程序化请求做风控，常见返回码（以 bilibili 为例，其他站点类似）：

| 现象 | 典型码 | 含义 | 应对 |
|---|---|---|---|
| 未登录 | `-101` / HTTP 401 | 账号未登录 | 走登录流程（见 7.3） |
| 风控校验失败 | `-352` | 指纹/行为风控 | 补浏览器指纹 cookie（buvid3/buvid4 等） |
| 访问权限不足 | `-403` | 高级风控（缺关键指纹参数） | 攻坚（如 acc/info 缺 `w_webid`）或暂接受兜底 |
| 请求过快 | `412` / `-799` | 频控 | 降频 + 退避重试 |

**应对原则**：
1. **两段解析响应**：先解通用外壳 `{code, message}`，`code != 0` 直接返回干净错误（避免错误响应体结构差异引发迷惑性 parse 失败）；`code == 0` 再解全包到业务结构。
2. **非致命回退**：元数据富信息（作者简介、标签描述等）获取失败时回退基本字段（name + id + homepage），不影响主流程下载。
3. **勿盲信过时资料**：站点风控持续升级，社区逆向方案（博客/issue）可能过时（bilibili 曾从 `dm_img_*` 参数升级到 `w_webid`）。先 curl 实测当前响应（见第十五节），再定方案。

### 7.3 登录态管理

许多站点资源（高清/个人信息）需登录态。登录方式按站点：

- **OAuth**（如 pixiv）：`OpenWindow` 打开授权页 → 拦截 callback URL（见第十节）。
- **扫码登录**（如 bilibili）：调站点 QR generate 接口取二维码 → `OpenWindow` 用 `data:URL` Navigate 显示二维码（**不要用 `ExecuteScript(document.write)`，有 UAF 风险，见第十节**）→ 轮询 QR poll 接口，成功时响应 `Set-Cookie` 携带登录态。

**登录态持久化**（跨重启）：

```go
// 登录成功后：导出 cookie 加密存储
cookies := client.ExportLoginCookies()       // []*http.Cookie
data, _ := json.Marshal(cookies)
ctx.SetValueEncrypted("login_cookies", string(data))

// 启动期恢复
raw, _ := ctx.GetValue("login_cookies")
var cookies []*http.Cookie
json.Unmarshal([]byte(raw), &cookies)
client.ImportCookies(cookies)
```

`http.Client` 用 `CookieJar` 自动管理 cookie（登录响应的 `Set-Cookie` 自动捕获，后续请求自动带）。敏感 cookie（SESSDATA 等）务必用 `SetValueEncrypted` 加密存储。

**未登录引导模式**（推荐）：`Create` 检测未登录时，异步弹登录窗 + 返回"请扫码后重试"错误，主程序提示用户；用户登录后重新 Create。避免阻塞主线程等登录。

```go
func (h *Handler) Create(ctx context.Context, url string) (*sdkdto.TaskCreateResult, error) {
    if !h.loggedIn() {
        h.autoLoginAsync()   // 异步弹登录窗（CAS 去重，避免重复弹）
        return nil, errors.New("未登录，请完成登录后重试（登录窗口已弹出）")
    }
    // ... 正常 Create
}
```

## 八、插件自存信息

统一 KV 存储（`plugin_storage` 单表），明文与加密共存。**取代旧的 `plugin_data` 与加密存储**。

### 8.1 存取 API

```go
// 明文
ctx.SetValue("downloadPath", "/data")
v, _ := ctx.GetValue("downloadPath")        // v 是 *StorageValue：v.Value 为明文，v.SchemaVersion 为写入时的配置 schema 版本
path := ""
if v != nil { path = v.Value }

// 加密（敏感数据，存密文、读自动解密）
ctx.SetValueEncrypted("apiToken", secret)
av, _ := ctx.GetValue("apiToken")           // 自动解密，av.Value 为明文
token := ""
if av != nil { token = av.Value }

// 删除 / 全部
ctx.DeleteValue("downloadPath")
all, _ := ctx.GetAllValues()                // map[key]*StorageValue（加密项已解密）
```

读取（`GetValue`/`GetAllValues`）对加密项**透明解密**，返回 `*StorageValue`（含明文 `Value` 与 `SchemaVersion`，见 8.3）；key 不存在时 `GetValue` 返回 `nil`。插件只在**写入**时分 `SetValue`/`SetValueEncrypted`。

### 8.2 用户设置（settings）

在 `plugin.json` 根级 `settings` 段声明用户设置项后：
- 主程序在插件管理页渲染表单（按 `type` 分发控件、按 `group` 分组），用户编辑后由主程序按声明的 `encrypted` 路由 `SetValue`/`SetValueEncrypted` 存入。
- 插件用 `ctx.GetValue(key).Value` 读取用户配置值（统一为 string，integer 等类型自行转换）；`GetValue` 返回 `*StorageValue`，key 不存在时为 `nil`。
- 设置保存/重置落库后，宿主向插件推送设置变更通知——用 `WithSettingChangeHandler` 注册处置函数（见四节），在处置函数里重新 `GetValue` 即可拿到新值（无需重启进程生效，契约 16）。

### 8.3 配置 schema 版本与迁移

插件升级时旧版本写入的配置（settings 与自存 KV）仍保留在 `plugin_storage`（升级保留 `plugin_id`、不清数据）。若新版本改了配置结构（key 改名、值格式变、加密预期变），旧值会**语义丢失**——读到旧值喂入新逻辑，静默错配。`configSchemaVersion`（plugin.json 顶层整数）让插件感知并迁移旧配置：

- 每条值写入时由主程序盖 `schema_version` 戳（= 插件当前声明的 `configSchemaVersion`）；插件 `GetValue` 时拿到每条值的 `SchemaVersion`。
- 插件在 `Activate` 开头用 SDK 助手 `plugin.MigrateConfig` 自行迁移。

```go
import (
    sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
    "github.com/lvfeng-z/library-squirrel-sdk/plugin"
)

func Activate(ctx sdkdto.PluginContext, ...) {
    // 第一件事：配置迁移（幂等，best-effort）
    plugin.MigrateConfig(ctx, 3, map[int]plugin.MigrateStep{
        2: func(ctx sdkdto.PluginContext) error { // v1 → v2：dlQuality 改名 downloadQuality
            old, _ := ctx.GetValue("dlQuality")
            if old != nil && old.SchemaVersion < 2 {
                ctx.SetValue("downloadQuality", old.Value) // 主程序自动盖新版本戳
                ctx.DeleteValue("dlQuality")
            }
            return nil
        },
        3: func(ctx sdkdto.PluginContext) error { /* v2 → v3 */ return nil },
    })
    // 注册扩展点、读配置 ...
}
```

要点：
- **`configSchemaVersion=0`（缺省）= legacy**：不参与版本管理，主程序不检测/告警，插件也不调 `MigrateConfig`——行为同未启用。要用迁移从 `1` 起递增。
- **best-effort + 幂等重跑**：某步报错时跳过该 key、记日志、继续激活（不阻断）；下次 `Activate` 重跑时已迁 key（版本=目标）自动跳过——断点续传。此重跑**与任务模块的失败重跑无关**。
- **不保证跨 key 原子性**：联动配置迁移中存在暂时不一致窗口，靠幂等重跑最终一致；建议联动 key 放同一迁移步。
- **降级**（行版本 > 声明，如装旧版覆盖新版）：主程序告警、不自动迁移。
- 主程序激活后会扫 `plugin_storage` 行，存在 `schema_version < configSchemaVersion` 的行则日志告警（迁移未完成或插件未声明 `MigrateConfig`），作为安全网。

### 8.4 settingsResolver：设置驱动的派生面参与度

用户改了插件的设置项后，该插件在主程序各派生面（前端扩展呈现、作品/作者拉取候选、URL 监听、自定义资源类型、能力集合）上的**参与状态**默认是激活期定死的——设置值不在激活快照里。`settingsResolver` 让插件把「设置 → 条目参与度」的映射以**纯函数脚本**形式随包分发：主程序内嵌 JS 引擎执行它，改设置后立即重算并热生效（无重启、无整页刷新）。**不带该声明的插件行为零变化**。

#### 清单声明

```jsonc
"settingsResolver": { "script": "resolver.js", "contractVersion": 1 }
```

- `script`：脚本文件名，住**插件包根目录**（裸文件名，不含路径分隔符）。
- `contractVersion`：resolver 契约版本，当前唯一受支持值 `1`。
- 安装闸门：文件在场且 ≤64KB；语法可解析；以声明的设置**默认值** dry-run 一次，输出须通过 shape 校验且条目都在清单声明集内——不合格拒收安装。
- 纯 UI 插件（无 `entryFile`）同受支持：脚本由宿主执行，零进程。

#### 脚本契约

脚本必须在**顶层**定义名为 `resolve` 的函数。每次求值在全新运行时中先执行一遍脚本顶层代码，随后以输入对象为唯一实参调用 `resolve` 一次，取返回值作为输出（顶层代码的作用不跨求值保留）。

**输入**（实参形状）——该插件的全量设置快照：

```jsonc
{ "settings": { "<key>": "<value>" } }
```

**输出**（返回值形状）——当前完整意愿：

```jsonc
{
  "version": 1,
  "entries": [
    { "point": "workFetch", "id": "main", "active": false, "reason": "用户关闭了高质量模式" }
  ]
}
```

- `point` 取值（封闭词汇表）：`workFetch` | `siteAuthorFetch` | `siteBrowsers` | `resourceTypes` | `frontendExtensions`。`resourceTypes` 条目的 `id` = 资源类型串，其余面的 `id` = 清单条目 id。
- 覆盖只能作用于**清单已声明条目**——不能凭空造新条目、新 URL 模式（账 = 清单，态 = 覆盖）。声明集外条目被单条拒收（记日志），不株连其余条目。
- **快照语义**：每次输出 = 当前完整意愿，整体替换上一次覆盖表；**未列出的条目 = 基线参与**。脚本不需要（也不应该）记住上次输出过什么。
- `reason` 可选字符串：管理页状态抽屉里停用条目悬浮展示的停用缘由。
- 未知顶层字段忽略。

#### 纪律与限制

- **纯函数纪律**：同一设置输入必产出同一输出。求值环境为**零宿主绑定沙箱**——无 I/O、网络、文件、计时器；`Date` 与 `Math.random` 已从运行时删除。确定性是「重启后由持久 KV 重算重建同一状态」的前提（覆盖表零持久化，每次激活末尾重求值）。
- **超时 500ms**：超预算即中断，本次求值落败。
- **体积上限 64KB**：超限安装即拒收。
- **设置值以 KV 字符串形态喂入**：按设置声明，值统一以 string 存储——boolean 设置喂入的是 `"true"`/`"false"`，integer 是 `"20"`。脚本比较前用 `String()` 归一，勿假设拿到原始类型。加密项已解密后喂入（脚本与插件进程同信任级）。
- **语法面锚定 ES2015**：`const`/箭头函数/模板串/解构可用；`async`/`await`、可选链（`?.`）等 ES2017+ 语法**勿用**——宿主引擎（goja）不支持。
- **SDK 本地 harness 通过 ≠ 宿主语法面通过**：node 的语法面宽于宿主引擎（`library-squirrel-sdk/settingresolver/harness.mjs` 顶部「已知差异」）。harness 用于本地预演求值行为与安装闸门校验，语法面纪律须自行遵守。

#### 失败语义

求值失败（语法错/超时/运行异常/输出 shape 不合法/脚本装载失败）**不炸宿主、不构成激活失败**：主程序保留上一次覆盖表（首次失败 = 无覆盖 = 全基线参与），记日志，管理页状态抽屉显著标注**求值降级**（失败分类与信息，提示参与度展示可能滞后于最新设置）。恢复手段：重新保存该插件的设置项或重启（无「立即重算」按钮——降级是异常态）。

#### 触发点（宿主独占）

主程序在两个时机求值：① 激活相位末尾（基线注册完毕、晚于插件进程 Activate RPC——插件可在其中完成配置自迁移，读到的是迁移后设置）；② SaveSetting / ResetSetting 落库后（异步执行，保存响应不被阻塞；同一插件的求值串行化且在途完成后只跑最新输入）。插件没有自主触发重跑的入口。

#### 能力边界（三层刻画）

1. **真相层只管条目「在场/缺席」**：resolver 输出的 `active` 决定清单条目是否参与派生面（菜单项消失/恢复、拉取候选退出/恢复等）。
2. **组件在场时的内部表现不经真相层**：插件组件（页面/弹窗/渲染器）渲染后的内部行为——包括读自身设置做自适应（如按下载质量设置切换默认选项）——属插件自由，与 resolver 无关（插件进程内 `GetValue` 现读，天然热）。
3. **条目的结构性属性 v1 不可调**：`order`/`props`/`position`/`target` 等结构性属性不能经 resolver 修改。需要「同一功能两种形态」时用**清单声明变体条目 + resolver 切换参与**模式：声明两个条目（不同 props/position），resolver 按设置只让其中一个参与。

#### 示例

最小完整示例见测试插件：`library-squirrel-plugin-test/plugin.json`（根级 `settings` 布尔开关 `enableParticipation` + `settingsResolver` 声明）与 `library-squirrel-plugin-test/resolver.js`（布尔关闭态停用 `frontendExtensions/test-article-viewer` 与 `workFetch/main` 两条目，URL 监听随 workFetch 条目联动摘除/恢复）。SDK 契约 TS 类型与本地 harness：`library-squirrel-sdk/settingresolver/`（`contract.d.ts` / `harness.mjs`）。

```js
// resolver.js ——『全量设置 → 条目参与度』纯函数（ES2015 语法面）
function resolve(input) {
	var settings = input && input.settings ? input.settings : {};
	var participate = String(settings.enableParticipation) !== "false"; // KV 字符串形态
	if (participate) {
		return { version: 1, entries: [] }; // 快照语义：未列出条目 = 基线参与
	}
	return {
		version: 1,
		entries: [
			{ point: "frontendExtensions", id: "my-menu", active: false, reason: "设置「显示菜单」已关闭" },
			{ point: "workFetch", id: "main", active: false }
		]
	};
}
```

### 8.5 用户决策偏好（偏好域）

插件经用户问答沉淀的**决策记忆**存储（宿主 `plugin_preference` 域）：插件问（自建 dialog + 前端通信，见第九章）→ 用户答 → 落宿主偏好域 → 用户可在主程序记忆管理页查看与删除，删除后插件下次**重新问**。契约 v13 起可用。

**与 plugin_storage / settings 的边界**（一句话判据）：**删掉它之后用户会被重新问吗？会 → 偏好域；不会 → settings/plugin_storage。** 偏好域存的是「用户的决策」（数据主人是用户，问答发生时才产生）；plugin_storage/settings 存的是「插件的配置」（用户主动设置、清单静态声明、表单渲染）。

**三方法**：

```go
// 读：无记录返回 (nil, false, nil) 不报错——无记录是合法状态（用户已删除或从未写入），
// 据此回落重新发起问答
v, ok, err := ctx.GetPreference("illust.form")
if err == nil && ok {
    // v 是 *PreferenceValue，消费 v.Data / v.SchemaVersion ...
}

// 写：整值覆写（同键已存在则整体重写），值恒为完整信封
err := ctx.SetPreference("illust.form", &sdkdto.PreferenceValue{
    SchemaVersion: 1,          // 值结构版本，初值 1，规则类值演进时自管升版
    Title:    "图文形态",       // 写入时随值携带，供宿主记忆管理页展示
    Description: "多图模式",
    Data:     `{"form":"multi"}`, // 插件自定义负载（JSON 文本），宿主只存不解释
})

// 列：本插件全部偏好键（跨插件键互不可见）
keys, err := ctx.ListMyPreferences()
```

**值信封约定**：`PreferenceValue` 四字段——`SchemaVersion`（顶层整数，初值 1；规则类值会演进，无版本的结构变更会静默损坏既有记忆，读取时高于自身支持版本应 fail-fast）、`Title`/`Description`（**写入时随值携带**——决策标题在问答发生时才确定，供宿主记忆管理页与插件设置区展示，区别于清单静态声明）、`Data`（插件自定义负载，JSON 文本形态，粒度编码在键或值内由插件自决）。

**写入纪律（文档约定，不强制）**：仅写**经用户问答确认的决策**——偏好域用户可见（记忆管理页），把插件内部状态当偏好写入会污染用户可见的记忆列表。

**无删除方法**：「忘掉」是用户权利，删除仅经主程序记忆管理页（设置 → 记住的选择）与插件设置区的删除入口——插件只能覆写、不能销毁记忆。偏好被用户删除后 `GetPreference` 即返回无记录，插件下次重新发起问答。

**旧宿主降级**：契约 <13 的宿主未实现偏好三 RPC，调用得 gRPC `Unimplemented`——按 5.1「Unimplemented 降级」优雅降级（回落为每次都问 / 提示升级主程序），禁止当作数据错误。

## 九、前端通信

插件与前端通过 **Wails Events** 双向通信（经主程序 gRPC 桥接）。

### 协议

- **topic 命名**：`plugin:{plugin-name}:{feature}:{action}`（如 `plugin:local-import:classify:request`）。`{plugin-name}` 用连字符形式（对应 `name` 小写连字符）。
- **data 格式**：`[]byte`（JSON 序列化）。

### 插件 → 前端

```go
data, _ := json.Marshal(payload)
ctx.PublishToFrontend("plugin:my-plugin:feature:action", data)
```
前端：`Events.On("plugin:my-plugin:feature:action", cb)`。

### 前端 → 插件

```go
ch, _ := ctx.SubscribeFrontend("plugin:my-plugin:feature:request")
for data := range ch {
    var req Request
    json.Unmarshal(data, &req)
    // 处理...
    resp, _ := json.Marshal(response)
    ctx.PublishToFrontend("plugin:my-plugin:feature:response", resp)
}
```
前端：`Events.Emit("plugin:my-plugin:feature:request", data)`。

> **注意**：插件阻塞等待前端响应时，务必设置超时（避免永久阻塞）。长期订阅建议配合 `UnsubscribeFrontend` 释放资源。

### 9.1 插件前端组件调用主程序后端

插件通过 Slot（view/embed/dialog/replaceView）加载的前端组件运行在主程序渲染进程内，可通过 `window.__PLUGIN_CTX__.custom.apis` 直接调用主程序后端接口（Wails IPC）。

```ts
// 在插件前端组件内（precompiled JS 工厂函数）
onMounted(function() {
  var apis = window.__PLUGIN_CTX__ && window.__PLUGIN_CTX__.custom && window.__PLUGIN_CTX__.custom.apis
  if (!apis) return
  // 调用主程序后端——查询插件列表
  apis.pluginApi.pluginQueryPage({ page: 1, pageSize: 10, total: 0 }, {})
    .then(function(result) {
      // result.data.data = 插件列表（Page<T>.data）
    })
})
```

**可用 API**（共 21 个模块）：`localTagApi`、`localAuthorApi`、`siteTagApi`、`siteAuthorApi`、`siteApi`、`workApi`、`workSetApi`、`searchApi`、`taskApi`、`recycleBinApi`、`pluginApi`、`pluginSettingApi`、`settingsApi`、`fileSysUtilApi`、`appLauncherApi`、`siteBrowserApi`、`pluginTaskUrlListenerApi`、`windowApi` 等。

**还可用**：`window.__PLUGIN_CTX__.vue`（Vue 实例）、`window.__PLUGIN_CTX__.globals.$message/$notify/$confirm`（Element Plus 全局方法）、`window.__PLUGIN_CTX__.globals.$router/$store`（路由与 Pinia）、`window.__PLUGIN_CTX__.theme.getCurrent()`（当前主题 id）。

> 分页响应结构：`ApiResult<Page<T>>` → `result.data.data`（数据列表），`result.data.dataCount`（总数）。

## 十、原生窗口（OpenWindow，仅 Windows）

打开 WebView2 弹窗，常用于 OAuth 登录等需要浏览器交互的场景。

```go
import sdkwindow "github.com/lvfeng-z/library-squirrel-sdk/window"

win, err := sdkwindow.OpenWindow(sdkdto.WindowOptions{
    Title:  "登录",
    Width:  800,
    Height: 700,
    URL:    "https://...",
    DataPath: "",  // WebView2 用户数据目录，空用默认
    OnNavigationStarting: func(uri string) bool {
        return !strings.HasPrefix(uri, "myapp://")  // 返回 false 拦截导航
    },
}, ctx.GetMainWindowHandle())  // ownerHWND，传主窗口句柄使弹窗置顶
if err != nil { ... }

// 等待回调 URL（阻塞，带超时）
callback, err := win.WaitForNavigation("myapp://", 5*60*1000)
win.Close()
```

**WindowOptions 字段**：`Title`、`Width`、`Height`（0 时默认 800×600）、`URL`、`DataPath`、`OnNavigationStarting`。

**WindowHandle 方法**：`Close()`、`SetTitle(title)`、`WaitForNavigation(urlPrefix, timeoutMs)`、`ExecuteScript(js)`、`Done() <-chan struct{}`。

> **`ExecuteScript` UAF 风险**：`ExecuteScript` 通过 COM 异步回调执行 JS，handler 经 `unsafe.Pointer` 传递，存在生命周期 UAF（use-after-free）风险——可能触发插件子进程堆损坏（Windows 下 `0xc0000374`）。需要往窗口注入内容的场景（如 `document.write` 显示二维码/HTML），改用 **`data:URL` + 重新 Navigate** 规避（把内容编码为 `data:text/html;base64,...` 作为窗口 URL，或初始 `URL` 直接用 data URL）。仅做导航拦截（`WaitForNavigation`）不触发此问题。

> `ctx.GetMainWindowHandle()` 返回主窗口 HWND（由主程序在 Activate 时注入），作为 `ownerHWND` 让弹窗置顶主窗口。**仅 Windows 支持**，其他平台返回错误。

## 十一、静态资源

### URL 规约

```
http://wails.localhost:{backend-port}/plugin/{publicId}/{cacheKey}/{relativePath}
```

- `publicId` 即插件 `id`（反向域名，URL 中占一段）。
- `cacheKey` 为缓存键 = plugin.json `buildId`（构建身份标识，构建时由 build.ps1 以 `git describe` 注入；未打标包回落 `version`）。构建变化必换 URL/ETag，长缓存随之失效。
- 后端在注册前端扩展时自动把 `source`/`icon` 的相对路径转为上述完整 URL，前端组件直接用（menu 的 `icon` 例外支持 `ep:<Name>` 宿主图标名引用，原样透传由前端解析——见「前端扩展」节）。
- 插件代码内可用 `ctx.GetPluginRoot(false)` 获取插件根目录绝对路径。

### 可访问范围（插件目录即静态站点根）

静态资源服务直接服务**插件根目录**：目录内打包的全部文件——组件 JS/CSS、图标、组件运行时 fetch 的图片/字体/数据等额外资源——均可经上述 URL 访问，无需在清单声明。含 `..` 的路径与解析后落在插件根目录之外的路径返回 404（publicId→插件根目录的路由隔离与穿越防护）。

### 缓存

静态资源带 `ETag` + `Cache-Control: public, max-age=31536000, immutable`（基于版本号），版本升级自动失效。

## 十二、打包与发布

### build.ps1 步骤

插件 `build.ps1` 按以下顺序：

1. **前端构建**（有 UI 组件时）：`cd frontend && yarn install && yarn build`（输出预编译 JS/CSS 到 `views/`）。
2. **Go 构建**：`go build -o {entryFile} .`（生成可执行文件）。
3. **打包 dist**：复制 `plugin.json`、可执行文件、`views/`、`assets/` 等到 `dist/`。
4. **压缩**：`Compress-Archive dist/* -DestinationPath dist/{name}.zip`。

> **PowerShell 注意**：`Compress-Archive` 的进度条在某些 PowerShell 版本触发 `IndexOutOfRangeException` bug。可在压缩前设 `$ProgressPreference = 'SilentlyContinue'` 抑制进度输出。

### build.ps1 必须复制所有资源目录

前端要访问的目录（如 `views/`、`assets/`）必须被 `build.ps1` 复制到 `dist/`——静态资源按插件根目录内的实际文件服务，**漏打包的文件安装后 404**。

### dist 目录结构

```
dist/
├── plugin.json
├── my_plugin.exe        # 运行时插件（纯 UI 插件无此项）
├── views/               # 预编译组件（有 UI 时）
│   └── panel.js / style.css
├── assets/              # 图标等
└── my-plugin.zip        # 安装包
```

### 安装

- **手动安装**：插件管理页「安装」→ 选择 ZIP → 主程序 `InstallFromPath` 解压到 `plugin/package/{publicId}/{version}/` 并写库。
- **捆绑插件**：放 `resources/bundled-plugins/`，主程序首次启动自动安装（已安装则跳过）。

### 版本管理

- **单版本**：同一 `publicId` 不支持多版本共存，DB 只保留一条记录。
- **升级**：通过「修复」（`Reinstall` 从备份恢复）或「选择安装包修复」（`ReinstallFromPath` 指定新 ZIP）。流程：停旧版运行时并删除旧版目录（`deactivate`，仅停进程与删文件，**不标记卸载、不清插件配置**）→ 以重装模式解压新版、复用同 `publicId` 的 DB 记录（保留 ID 与 CreateTime，覆盖版本/路径等字段）→ 按原记录的信任状态激活新版（未信任的插件修复/换版后不自动激活、需用户信任才运行；捆绑来源恒为已信任）。**升级保留插件的 `plugin_storage` 配置数据**（仅替换程序文件与 DB 记录字段），为后续配置版本迁移提供前提。

## 十三、卸载行为

卸载插件时，主程序执行：
1. 停止插件子进程（`Shutdown` RPC → 超时强杀）。
2. 清理扩展点：宿主激活期派生的 WorkFetcher/SiteBrowser 注册条目与 URL 监听派生索引随进程表一并清空（`UnloadPlugin` 的 `UnregisterAll` 链），Slot 推送随之注销。
3. 清理静态资源注册。
4. **前端刷新**：如果插件含 `view`/`replaceView` slot，前端执行 `window.location.reload()` 重新加载（清除已渲染的插件组件与模块缓存，保持当前页面 URL）。
5. 插件前端组件的 CSS 通过 `link[data-plugin-id]` 标签管理，可在 `useSlotSyncListener` 的 `unloadPluginStyles` 中清理。

> reload 后主程序内置路由（`routes.ts` 静态定义）能直接匹配当前 URL，无需等待动态注册。

## 十四、完整示例

参考真实插件：
- **pixiv 插件**（`library-squirrel-plugin-pixiv`）：运行时插件，含 WorkFetcher + SiteBrowser + OAuth 登录（OpenWindow）+ 统一自存信息（token 加密存储）+ siteBrowserList Slot（前端扩展现仅站点浏览器入口这一类，其余 kind 均无，清单见其 `plugin.json`）+ 前端调用主程序后端（`window.__PLUGIN_CTX__`）。
- **local-import 插件**（`library-squirrel-plugin-local`）：含前端通信（`PublishToFrontend`/`SubscribeFrontend`）+ 预编译 Vue 组件 dialog Slot。

## 十五、调试与诊断

插件是独立子进程，调试不同于普通 Go 程序。本节给出经实践验证的诊断方法。

### 15.1 日志查看

- **插件业务日志**：写入主程序 `log/server.log`，前缀 `Plugin[插件名].模块`（如 `Plugin[bilibiliSuite].BilibiliAPI`）。插件用 `ctx.Infof/Warnf/Errorf` 写入。
- **子进程崩溃**：插件 panic 输出在主日志，前缀 `plugin.插件文件名.exe:`（如 `plugin.bilibili_plugin.exe: panic: ...`）——子进程崩溃先找这个前缀。
- **前端日志**（仅 dev）：`log/frontend.log`，含插件前端组件的 `console.*` 与未捕获异常。
- **SDK/框架日志**：`[DEBUG] plugin.插件文件名.exe:` 前缀（如 RetryReader 建连、gRPC 握手），主日志 DEBUG 级别可见。

### 15.2 第三方 API/页面数据源验证（写代码前必做）

**不要盲猜站点 API/页面的字段名与结构**——先 curl 实测确认。常见踩坑：假设字段名 `abstract`/`description` 实际是 `content`/`short_content`；假设对象含某字段实际不含（如用户信息对象无 `sign`，sign 在别处或根本不返回）。

```bash
# API：带 UA/Referer/cookie 模拟插件请求
curl -sL -A "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 ..." \
  -e "https://目标站点/" "https://api.xxx.com/endpoint?param=1" | head -c 1000

# 页面：确认 __INITIAL_STATE__ / 关键字段是否存在
curl -sL -A "Mozilla/5.0 ..." "https://www.xxx.com/page/123" | grep -oE "字段名|__INITIAL_STATE__"
```

验证要点：响应字段名、字段是否真有值（数据源可能"字段存在但内容稀缺"——如标签简介多数为空，非 bug，兜底处理）、风控码（-101/-352/-403 等）。

### 15.3 诊断日志技巧

定位风控/字段问题时，在请求处打印请求参数 + 响应 body 片段：

```go
c.logger.Infof("请求诊断: params=%v cookie项数=%d", params, len(jar.Cookies(u)))
// 业务错误统一附 body 片段（截断避免刷屏）
return fmt.Errorf("API 业务错误: code=%d message=%s body=%s", code, msg, truncate(body, 300))
```

诊断完成后移除诊断日志或降级为 `Debugf`，避免污染生产日志。

### 15.4 常见陷阱

- **Go regexp repeat 上限 1000**：`regexp.MustCompile("x.{0,1500}")` 启动期 panic（`invalid repeat count`），插件子进程直接退出，主程序看到"插件启动失败 exit status 2"。改用 `.*?` 非贪婪匹配到边界标记，或 `{0,1000}` 以内。
- **页面 JSON 嵌套提取**：`__INITIAL_STATE__` 里的对象常多层嵌套（如 `module_author.avatar.fallback_layers.layers[]`），正则 `"x":\{.*?\}` 会停在第一个内嵌 `}`——应匹配到下一个字段边界（如 `"x":.*?module_collection`）而非 `}`。
- **插件改动需重装才生效**：插件是子进程 + ZIP 分发，改代码后必须 `build.ps1` 重新打包 + 主程序重装（"修复"或重装 ZIP），仅 `go build` 不重装不会生效。
- **子进程 panic 未必有清晰上报**：插件 init 期 panic（如包级 `regexp.MustCompile` 失败）子进程直接退出，主程序日志的 `plugin.xxx.exe: panic` 行是定位关键。

## 十六、最佳实践与陷阱

1. **Activate 用标准签名**：`WithActivate(func(ctx))`，需要依赖注入时用闭包捕获，不要改签名。
2. **优先声明式 Slot**：UI 扩展用 `plugin.json` 声明，无需子进程（纯 UI 插件）。
3. **静态资源要打包进 dist**：插件目录即静态站点根，前端要访问的所有目录（`views/`、`assets/` 等）必须由 `build.ps1` 复制到 `dist/`，漏打包安装后 404。
4. **路径用相对的**：`plugin.json` 中 `icon`、`source` 路径用相对插件根目录的相对路径，后端自动转完整 URL。
5. **敏感数据用 SetValueEncrypted**：token、密钥等用加密存储，读取透明解密。
6. **前端通信加超时**：阻塞等待前端响应必须设超时，避免永久阻塞。
7. **OpenWindow 传 ownerHWND**：`ctx.GetMainWindowHandle()` 作为 owner，否则弹窗不置顶。
8. **预编译组件禁用 `import as`**：需要别名直接修改变量名。
9. **vueSource 的 source 是 `{vue, js?, css?}`**：不是 `{entry}`；`js/css` 是可选预编译缓存。
10. **错误处理**：所有 API 返回 error，务必处理并用 `ctx.Errorf` 记录日志。
11. **插件前端调主程序后端**：用 `window.__PLUGIN_CTX__.custom.apis`，不要硬编码 Wails method ID。
12. **replaceView 的 target 要匹配路由 name**：主程序路由 name 在 `routes.ts` 静态定义（如 `taskManage`、`settings`），插件 target 必须与之完全一致。
13. **embed 需主程序暴露插槽位**：插件声明 embed slot 的 `position` 必须对应主程序某处 `<EmbedSlotRenderer position="xxx">` 才会渲染。
14. **站点数据源先 curl 验证**：写代码取站点 API/页面前，先 curl 确认响应结构与字段名（见第十五节），勿盲猜字段——字段名常与文档/社区资料不符，且数据源可能内容稀缺（字段在但值空，兜底处理）。
15. **风控失败非致命回退**：作者/标签富信息（简介/等级）被站点风控挡住时，回退基本字段（name + homepage），不因富信息缺失让 `CreateWorkInfo` 整体失败（见 7.2、第六节 CreateWorkInfo 落库）。
16. **登录态加密持久化 + 未登录引导**：cookie/credential 用 `SetValueEncrypted` 加密存储跨重启；`Create` 检测未登录时异步弹登录窗 + 返回"登录后重试"，不阻塞主线程（见 7.3）。

## 十七、插件信任模型（来源追溯与运行门控）

主程序对第三方插件采用**来源追溯 + 知情同意 + 运行门控**的最小信任模型。插件作者需了解：

- **来源由主程序判定，不需插件声明**：插件来源（bundled 官方捆绑 / local 本地安装 / url / marketplace）由主程序按安装入口自动判定并写入 `plugin` 表，**`plugin.json` 无需也无可声明 source/trust/integrity 字段**——这类自声明可被伪造，不作信任锚。
- **安装时用户知情同意**：用户安装第三方插件（非官方捆绑）时，主程序弹窗告知「该插件将获得完整宿主能力（读写资源库、创建任务、网络、原生窗口）」并由用户确认。确认后插件标记为 trusted；绕过确认的异常安装标记为未信任。
- **未信任插件不运行**：`trusted=false` 的插件**不会被激活**（不启动子进程）。用户需在插件管理页手动「信任」后才运行——这是主程序与用户之间的信任契约，不经插件代码，插件作者无能为力。
- **运行后能力仍全开**：一旦 trusted 运行，插件经 `PluginContext` 拥有的全部宿主能力（数据读写、任务、网络、窗口）**不受信任状态裁剪**。当前模型不做沙箱隔离与能力裁剪（完整沙箱属后续规划）；即用户「信任」即等于授予完整权限，**请你在插件文档中如实说明插件的权限行为**。
- **构建身份（buildId）**：构建管线（build.ps1）自动把 `git describe` 输出写入 plugin.json `buildId`，主程序以它判同构建（捆绑插件升级检测）并作前端资产缓存键。插件作者无需手写、不应手改（见第十八节）。
- **受限模式**：用户可开启「受限模式」（设置页开关），启用后启动时仅激活官方捆绑插件、跳过所有第三方——用于排查问题时的安全启动。第三方插件在受限模式下不运行。
17. **HTTP Transport 分离 + 代理决策**：API 路径（风控敏感）与下载路径（重连代价高）用不同 Transport（`sdkproxy.NewTransport` 两态）；代理决策走宿主三级解析（显式设置 > 系统代理 > 环境变量，见 7.1），`DisableKeepAlives` 默认开、连接复用 opt-in。
18. **`ExecuteScript` 有 UAF 风险**：注入窗口内容改用 `data:URL` Navigate，不要 `ExecuteScript(document.write)`（见第十节）。
19. **manifest 手填 contractVersion**：`contractVersion` 是 plugin.json 的**显式手填字段、不随 SDK 自动跟随**——发布前须把它手动对齐目标主程序支持的契约版本（当前 16）；不声明或版本不匹配会被主程序拒绝加载（见「契约版本协商」）。
20. **能力声明与实现一致**：实现 `WorkOrderQuerier` 的 workFetch 条目须在其 `options` 含 `"workOrderQuery"`、实现 `WorkSetRelationQuerier` 须含 `"workSetRelationQuery"`、声明站点作者拉取的插件须在 `extensions.siteAuthorFetch` 声明条目（`id`/`name` 必填）并在 `sites` 列出其服务的站点键、需声明 URL 监听的 workFetch 条目须写 `urlPatterns`；声明而未实现（缺 `WithWorkFetcher`/`WithSiteAuthorFetcher` 对应条目实现）或实现而未声明，均不符契约（见「能力声明」）。
21. **resourceViewer 用 render.Context**：插件资源渲染器 props 是 `{context: render.Context}`（非主程序 `WorkFullDTO`）；类型从 SDK `dto/render` 引用，禁用主程序展示 DTO 替代（见「资源渲染器契约」）。
22. **共享枚举用 SDK 常量禁字面量**：store_type/resource_type/generation 一律用 `sdkdto.*` 常量，禁硬编码字面量（见「共享枚举常量」）。

## 十八、身份与版本体系速查（开发者视角）

整套体系是「**一个身份键 + 五条版本轴**」：身份键回答"这是哪个插件"，五条轴各自回答一个独立的版本问题。核心纪律：**每条轴只在它回答的那个问题变化时才动，不混用**。

### 身份键：id（= publicId），一次性决定，终身不变

- `id` 即全局身份键 publicId。格式为反向域名 `com.<你拥有的域名>.<插件名>`（个人开发者可用 `io.github.<用户名>.<插件名>`），至少两段 label、字符集限字母/数字/连字符/点——安装期强校验，含下划线、斜杠或单段的 id 直接被拒。
- **第一个版本发布后 id 永不改**：id 变更等于做了一个新插件（新记录、新目录、新身份），旧的用户设置（plugin_storage）与任务关联不会跟随。
- id 全局唯一，请用自己拥有的域名，防止与他人插件撞车。
- `author` 是纯展示属性：改名随意，对身份零影响。

### 五条版本轴：改了什么，才动什么

| 你改了什么 | 动哪条轴 | 谁维护 | 忘了动的后果 |
| --- | --- | --- | --- |
| 纯代码修复 / 内部重构 | 什么都不动 | — | 无后果，buildId 自动感知 |
| 功能发布、行为变化 | `version` | 插件作者 | 失去人读语义与升降级排序线索 |
| SDK 协议（gRPC 接口）破坏性变更 | `contractVersion`（见第三节「契约版本协商」） | 插件作者与主程序协商 | 主程序加载时拒绝（fail-fast），不会静默出错 |
| settings 设置项结构变化 | `configSchemaVersion`（见 8.3 配置迁移） | 插件作者 | 旧配置感知不到结构变化，`MigrateConfig` 不触发 |
| 任务 PluginData JSON 格式变化 | PluginData 顶层 `schemaVersion`（见第六节「plugin_data 格式版本约定」，插件完全自管） | 插件作者 | 旧代码读到高版本数据 fail-fast 拒绝执行，防静默损坏 |
| 任何源码状态变化 | `buildId` 自动变 | 构建管线（build.ps1 以 `git describe` 打标） | — |

### 三个判同信号的分工

- 判「**是不是同一份构建**」→ buildId：机器判同，驱动捆绑升级检测（已装与 zip 的 buildId 不一致即重装）与前端资产缓存失效（重构建必换 URL/ETag，见第十一节）。
- 判「**升还是降**」→ version：语义排序，人读。
- 判「**能否兼容运行**」→ contractVersion：协议边界，过新/过旧均拒绝。

### 开发迭代流

```
改代码 → 跑 build.ps1（自动打标 buildId）→ 主程序重启
  → buildId 与已装不同 → 自动升级重装 → 落新目录、清旧目录
  → plugin_storage 用户设置/凭据保留（按记录 ID 关联，重装不丢）
```

发布节奏：`version` bump + commit + 打 tag（如 `v1.2.0`，buildId 转为 tag 基准、获得人读语义）→ `task build:plugins` 产出 zip（产物校验 buildId 非空，漏打标整体失败）→ 正式发布/收官换装时 `task build:plugins:official` 显式官方化（指纹入 locked_config 名单；dirty 构建被拒绝——官方名单=受认可发布的注册表，日常开发打包不入名单）。只重建个别插件时用 `task build:plugins PLUGINS=<短名>`（逗号分隔；短名/完整仓库名/zip 名均可，不写 PLUGINS 即全部）。

### 两个开发期特有的坑

1. **dirty 盲区**：`git describe --dirty` 只区分"有无未提交改动"——同一 commit 下，前后两天各构建一次 dirty 包，buildId 相同，捆绑升级判定会认为"没变"而漏掉重装。开发期遇到（改了代码但没 commit，升级没触发），用插件管理页的「修复 / 选择安装包修复」手动重装，或 commit 后再构建。
2. **不要手工编辑 zip 里的 buildId**：它同时是前端资产的缓存键，乱改会导致浏览器长缓存不失效（见第十一节缓存说明）。

## 十九、站点注册与站点身份（site_key）

站点身份 = `site_key`（SDK `identity` 注册表分配的品牌 slug，如 `pixiv`，站点在所有库、所有版本中唯一）；站点名纯展示、不参与任何身份判定。完整规范见 `doc/site-identity-spec.md`，本节给插件开发者最短路径。

### 何时需要注册

你的插件要对接**注册表未收录的新站点**时须先完成注册——站点行由主程序在启动期按注册表自动投影建行（`identity.All()` → insert-only，落注册表权威值），插件无需建站也无建站入口；未注册键的产物在导入/分享接收处被直接拒绝（报错文案即注册指引）。已收录站点（pixiv/bilibili/local，清单见 `identity/registry.go`）直接引用常量即可，无需注册。

### 注册步骤（PR 自助）

1. **选定键值**：取站点官方品牌名的稳定 slug（如 `mysite`），满足 `^[a-z][a-z0-9-]{1,30}$`（小写字母开头，小写字母/数字/连字符），不与既有条目近似。
2. **提 PR**：向 `github.com/lvfeng-z/library-squirrel-sdk` 的 `identity/registry.go` 常量块加条目，常量名用站点的 PascalCase 标识，并随 PR 写**站点级 ID 约定注记**（siteWorkId/siteTagId/siteAuthorId/siteWorkSetId 各取站点侧什么稳定 ID——首个接入插件的权威口径声明）：
   ```go
   // Mysite <一句话站点说明>。
   //
   // 站点级 ID 约定注记（同站点多插件产出收敛到同一条 norm）：
   //   siteWorkId    = ...
   //   siteTagId     = ...
   //   siteAuthorId  = ...
   //   siteWorkSetId = ...
   Mysite = Site{Key: "mysite", Name: "mysite", Homepage: "https://example.com"}
   ```
   虚拟站点（无真实主页）`Homepage` 留空串。
3. **维护者合并**：合并时查重（键值、常量名不与既有条目冲突，键值与站点官方品牌名一致）。
4. **生效预期**：注册表随 SDK 发布、主程序随 SDK 更新发布后生效——「合并 + 下次主程序发布」两步时延，注册时预留此窗口。判定：主程序启动后站点管理页经投影出现该站点行，且携带该键的产物导入/分享接收不再报未注册。

注册表只增不改：键一经发布永不重排、永不复用；站点改名只改权威名，键不动。

### 插件内使用 identity.* 常量（官方插件实例）

站点行由主程序启动期按 `identity` 注册表自动投影建行，插件无需建站也无建站入口——插件侧引用 `identity.*` 常量的场景是 Create 应答携带站点键：

**Create 应答带 SiteKey**（pixiv 插件 `work_fetch.go`；必填——主程序按键解析站点归属，缺失则该响应被跳过）：

```go
parentTask := &sdkdto.TaskCreateResponse{
    TaskName:   title,
    SiteWorkId: illustID,
    Url:        url,
    SiteKey:    identity.Pixiv.Key,
    // ...其余字段
}
```

### 两条纪律

1. **一律用 `identity.*` 常量，禁止手抄键值字面量**——统一引用防止拼写变体与注册表演进脱节，抄错会静默指向不存在的键而被拒（或指向错误站点）。
2. **站点侧 ID 须为站点侧稳定 ID**（`SiteWorkId`/siteTagId/siteAuthorId/siteWorkSetId 取站点自身体系的持久标识，禁用展示名/列表序号/URL 临时参数）——稳定性契约与治理分层见规范第五、六节。

## 插件直接提交任务（契约 25）

激活后从插件上下文断言 `submit, ok := any(pluginContext).(dto.TaskSubmitter)`，不支持时提示升级。条目须属于本插件、已启用并注册作品执行者。宿主按当前连接核对身份，任务 URL 只作资料。以下两种清单片段均对应 SDK README「主动提交任务」里的可运行示例。

- 只执行任务时使用 `"workFetch":[{"id":"main","name":"执行导入"}]`，在后台调用示例的单任务生产函数。保留 SDK 要求的 WorkFetcher 方法，直接提交不会回调 Create。
- 兼具 URL 路由时使用 `"workFetch":[{"id":"main","name":"导入","urlPatterns":["^https://example[.]org/"]}]`。手工输入链接仍经 Create 路由，插件动作直接提交示例中的分批父子树。执行时按实际来源填写站点键和资源类型。

单流最多 4096 个提交项，项 ID 最长 128 字节。所有流式父行须有 PluginTaskId，首块携带子行，续批沿用父标识和项 ID，最后一批填 last。独立任务可省略父标识。生产函数正常返回才表示完成，取消时返回 context.Canceled 等待清理回执。直接取消 RPC 可能丢失结果。保留、失败、清理数量均按叶子计。部分完成只允许重提回执中逐项确认为 none 的整项，unknown 或丢失回执须先核对任务管理。SDK 不重放。

### 中断放弃与清理回执的时序

取消、异常收流或缺末批声明的父树整树放弃：宿主先把该树持久化为「待清理」（执行与删除入口随即拒绝它），实际删除由宿主后台分批清理推进。回执最多等清理 5 秒（并受本次调用的截止时间约束）：窗口内确认清零的项按保留/回滚计数透出（放弃树的已透出子行经回滚计数折减）；超时或清理失败的项按 unknown 透出，清理仍在后台继续，完成后树行消失，宿主不补发回执。

对插件可感知的行为约束：unknown 项的结果未定——插件须保留原始选择并暂停该项的重提（如本地导入工作台保留勾选集并阻止同选择集再次发起），直到用户在任务管理确认未保留后再发起新的创建；已完成（complete）与明确回滚（回执计数可核对）的项不受清理后台化影响。URL 入口同理：宿主在已写入或结果待确认时终止本次路由，不再尝试下一候选插件。
