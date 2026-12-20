package extension

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/library-squirrel/backend/base/model/dto"
	"github.com/library-squirrel/backend/base/model/entity"
)

// parseManifest 按生产路径（json.Unmarshal 进 dto.PluginManifest）解析一份 plugin.json 文本
func parseManifest(t *testing.T, raw string) *dto.PluginManifest {
	t.Helper()
	var manifest dto.PluginManifest
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		t.Fatalf("解析 plugin.json 失败: %v", err)
	}
	if manifest.Extensions == nil {
		t.Fatal("解析结果 extensions 段缺失")
	}
	return &manifest
}

// manifestWithAllPackages 一份声明了四个能力包的清单：作品拉取（含两个可选方法组与 URL 监听模式）、
// 站点浏览器（单个条目）、站点作者拉取（单个实例条目、两个归属站点）、自定义资源类型（一个）。
const manifestWithAllPackages = `{
  "id": "com.example.plugin_a",
  "name": "插件甲",
  "version": "1.0.0",
  "contractVersion": 11,
  "extensions": {
    "workFetch": [
      {"id": "main", "name": "主处理器", "options": ["workOrderQuery", "workSetRelationQuery"], "urlPatterns": ["^https://www\\.example\\.com/"]}
    ],
    "siteBrowsers": [
      {"id": "main", "name": "站点浏览器", "description": "条目描述"}
    ],
    "siteAuthorFetch": [{"id": "main", "name": "作者源", "sites": ["bilibili", "pixiv"]}],
    "resourceTypes": [
      {"type": "com.example.panorama",
       "roles": [{"storeType": "image", "min": 1, "max": 0}],
       "primaryRoles": ["image"]}
    ]
  },
  "activation": {"type": 1},
  "entryFile": "plugin.exe"
}`

// TestApplyManifestDeclarationsCarriesPackages 四个能力包在激活期内存结构中逐字段可达：
// workFetch 条目的 options 与 urlPatterns、siteBrowsers 条目的 id/name/description、
// siteAuthorFetch 条目的 id/name/sites、resourceTypes 的声明字段
func TestApplyManifestDeclarationsCarriesPackages(t *testing.T) {
	info := &PluginInfo{PublicID: "com.example.plugin_a"}
	ApplyManifestDeclarations(info, parseManifest(t, manifestWithAllPackages))

	// options 与 urlPatterns：条目级声明逐项可达
	if len(info.WorkFetch) != 1 {
		t.Fatalf("workFetch 条目数 = %d, 期望 1", len(info.WorkFetch))
	}
	handler := info.WorkFetch[0]
	if handler.ID != "main" {
		t.Errorf("workFetch[0].ID = %q, 期望 main", handler.ID)
	}
	wantOptions := []string{CapabilityWorkOrderQuery, CapabilityWorkSetRelationQuery}
	if !slices.Equal(handler.Options, wantOptions) {
		t.Errorf("workFetch[0].options = %v, 期望 %v", handler.Options, wantOptions)
	}
	if !slices.Equal(handler.UrlPatterns, []string{`^https://www\.example\.com/`}) {
		t.Errorf("workFetch[0].urlPatterns = %v, 期望 [^https://www\\.example\\.com/]", handler.UrlPatterns)
	}

	// siteBrowsers：条目 id/name/description 逐字段可达（激活期派生注册的元数据源）
	if len(info.SiteBrowsers) != 1 {
		t.Fatalf("siteBrowsers 条目数 = %d, 期望 1", len(info.SiteBrowsers))
	}
	browser := info.SiteBrowsers[0]
	if browser.ID != "main" || browser.Name != "站点浏览器" || browser.Description != "条目描述" {
		t.Errorf("siteBrowsers[0] = {%s %s %s}, 期望 {main 站点浏览器 条目描述}",
			browser.ID, browser.Name, browser.Description)
	}

	// siteAuthorFetch：条目 id/name 与归属站点键逐项可达
	if len(info.SiteAuthorFetch) != 1 {
		t.Fatalf("siteAuthorFetch 条目数 = %d, 期望 1", len(info.SiteAuthorFetch))
	}
	fetch := info.SiteAuthorFetch[0]
	if fetch.ID != "main" || fetch.Name != "作者源" {
		t.Errorf("siteAuthorFetch[0] = {%s %s}, 期望 {main 作者源}", fetch.ID, fetch.Name)
	}
	wantSites := []string{"bilibili", "pixiv"}
	if !slices.Equal(fetch.Sites, wantSites) {
		t.Errorf("siteAuthorFetch[0].sites = %v, 期望 %v", fetch.Sites, wantSites)
	}

	// resourceTypes：类型值、结构角色基数、展示主体优先级逐字段可达
	if len(info.ResourceTypes) != 1 {
		t.Fatalf("resourceTypes 条目数 = %d, 期望 1", len(info.ResourceTypes))
	}
	decl := info.ResourceTypes[0]
	if decl.Type != "com.example.panorama" {
		t.Errorf("resourceTypes[0].type = %q, 期望 com.example.panorama", decl.Type)
	}
	if len(decl.Roles) != 1 || decl.Roles[0].StoreType != entity.StoreTypeImage ||
		decl.Roles[0].Min != 1 || decl.Roles[0].Max != 0 {
		t.Errorf("resourceTypes[0].roles = %+v, 期望 [{image 1 0}]", decl.Roles)
	}
	if !slices.Equal(decl.PrimaryRoles, []string{entity.StoreTypeImage}) {
		t.Errorf("resourceTypes[0].primaryRoles = %v, 期望 [image]", decl.PrimaryRoles)
	}
}

// TestParseManifestWithoutSiteKey 老清单（workFetch 条目未声明 siteKey）解析照常：
// 条目其余字段逐项可达，siteKey 缺省空串——可选字段不构成兼容性变化
func TestParseManifestWithoutSiteKey(t *testing.T) {
	const legacyManifest = `{
  "id": "com.example.plugin_a",
  "name": "插件甲",
  "version": "1.0.0",
  "contractVersion": 12,
  "extensions": {
    "workFetch": [
      {"id": "main", "name": "主处理器", "options": ["workOrderQuery"], "urlPatterns": ["^https://www\\.example\\.com/"]}
    ]
  },
  "activation": {"type": 1},
  "entryFile": "plugin.exe"
}`

	manifest := parseManifest(t, legacyManifest)
	if len(manifest.Extensions.WorkFetch) != 1 {
		t.Fatalf("workFetch 条目数 = %d, 期望 1", len(manifest.Extensions.WorkFetch))
	}
	handler := manifest.Extensions.WorkFetch[0]
	if handler.ID != "main" || handler.Name != "主处理器" ||
		!slices.Equal(handler.Options, []string{CapabilityWorkOrderQuery}) ||
		!slices.Equal(handler.UrlPatterns, []string{`^https://www\.example\.com/`}) {
		t.Errorf("老清单条目基础字段应照常解析, 实际 %+v", handler)
	}
	if handler.SiteKey != "" {
		t.Errorf("未声明 siteKey 的老清单应缺省空串, 实际 %q", handler.SiteKey)
	}

	// 激活期声明套用走整切片直赋，老清单条目在内存结构中同样可达
	info := &PluginInfo{PublicID: "com.example.plugin_a"}
	ApplyManifestDeclarations(info, manifest)
	if len(info.WorkFetch) != 1 || info.WorkFetch[0].SiteKey != "" {
		t.Errorf("激活期内存结构中老清单条目 siteKey 应缺省空串, 实际 %+v", info.WorkFetch)
	}
}

// TestDeriveCapabilitiesMatchesLegacyDeclaration 对照组：旧声明面（顶层 capabilities 段）与新声明面
// （extensions 内）描述同一插件时，激活期内存结构派生出的可选能力集合一致。
// 该断言锚定的是声明面迁移的映射忠实性——siteAuthorFetch 段在场对应旧 siteAuthorFetch 能力、
// workFetch[].options 各项对应旧同名能力；旧通行证 resourceTypeProvider 无派生对应物
// （自定义类型注册由 resourceTypes 段在场承担），故不在期望集合中。
func TestDeriveCapabilitiesMatchesLegacyDeclaration(t *testing.T) {
	// 对照组：旧清单声明 capabilities: ["siteAuthorFetch","workOrderQuery","workSetRelationQuery","resourceTypeProvider"]
	// + 顶层 resourceTypes 段；迁移后前三项分别落 siteAuthorFetch 段与 workFetch[].options
	legacyCapabilities := []string{CapabilitySiteAuthorFetch, CapabilityWorkOrderQuery, CapabilityWorkSetRelationQuery}

	info := &PluginInfo{PublicID: "com.example.plugin_a"}
	ApplyManifestDeclarations(info, parseManifest(t, manifestWithAllPackages))
	if got := deriveCapabilities(info); !slices.Equal(got, legacyCapabilities) {
		t.Errorf("派生能力集合 = %v, 期望与旧声明面一致 %v", got, legacyCapabilities)
	}

	// siteAuthorFetch 数组任一条目在场即派生该能力（条目数不限一）
	multiEntry := &PluginInfo{SiteAuthorFetch: []dto.SiteAuthorFetchDeclaration{{ID: "main"}, {ID: "alt"}}}
	if got := deriveCapabilities(multiEntry); !slices.Equal(got, []string{CapabilitySiteAuthorFetch}) {
		t.Errorf("双条目声明派生能力集合 = %v, 期望 [%s]", got, CapabilitySiteAuthorFetch)
	}

	// 未声明任何能力包的插件不派生能力（与旧清单未声明 capabilities 等价）；siteAuthorFetch
	// 空数组无条目在场，等同未声明
	if got := deriveCapabilities(&PluginInfo{}); got != nil {
		t.Errorf("无声明插件派生能力集合 = %v, 期望 nil", got)
	}
	if got := deriveCapabilities(&PluginInfo{SiteAuthorFetch: []dto.SiteAuthorFetchDeclaration{}}); got != nil {
		t.Errorf("空数组声明派生能力集合 = %v, 期望 nil", got)
	}
}

// TestRegisterPluginResourceTypesBySegmentPresence 自定义资源类型注册以 extensions.resourceTypes
// 段在场为启用条件（无另行声明的通行证字段）：声明即注册进 Registry
func TestRegisterPluginResourceTypesBySegmentPresence(t *testing.T) {
	const resourceType = "com.example.panorama"
	t.Cleanup(func() { entity.ResourceTypeRegistry.Unregister(resourceType) })

	info := &PluginInfo{PublicID: "com.example.plugin_a"}
	ApplyManifestDeclarations(info, parseManifest(t, manifestWithAllPackages))
	registerPluginResourceTypes(info)

	spec, ok := entity.ResourceTypeRegistry.Lookup(resourceType)
	if !ok {
		t.Fatalf("资源类型 %s 未注册进 Registry", resourceType)
	}
	if len(spec.Roles) != 1 || spec.Roles[0].StoreType != entity.StoreTypeImage || spec.Roles[0].Min != 1 {
		t.Errorf("Registry 中 roles = %+v, 期望 [{image 1 0}]", spec.Roles)
	}
	if !slices.Equal(spec.PrimaryRoles, []string{entity.StoreTypeImage}) {
		t.Errorf("Registry 中 primaryRoles = %v, 期望 [image]", spec.PrimaryRoles)
	}
}

// loaderWithPlugin 构造仅含一张已加载清单的 Loader（进程表直注，不经真实进程装载）——
// InterruptOnlyAfterExecution 查询面的条目寻址与参与度门控测试用
func loaderWithPlugin(publicId string, entries []dto.WorkFetchDeclaration) *Loader {
	l := &Loader{processes: map[string]*pluginEntry{}}
	l.processes[publicId] = &pluginEntry{info: &PluginInfo{PublicID: publicId, WorkFetch: entries}}
	return l
}

// TestInterruptOnlyAfterExecutionLookup 中断通知契约查询面：仅「已加载清单 × 指定条目 × 声明在场」
// 放行——未加载插件、未知条目、未声明条目一律 false（保守通知）；声明随当前加载版本取值
func TestInterruptOnlyAfterExecutionLookup(t *testing.T) {
	l := loaderWithPlugin("com.example.plugin_a", []dto.WorkFetchDeclaration{
		{ID: "main", Name: "主处理器", InterruptOnlyAfterExecution: true},
		{ID: "aux", Name: "辅助条目"},
	})

	if !l.InterruptOnlyAfterExecution("com.example.plugin_a", "main") {
		t.Fatal("已声明条目应放行")
	}
	if l.InterruptOnlyAfterExecution("com.example.plugin_a", "aux") {
		t.Fatal("未声明条目应不放行（保守通知）")
	}
	if l.InterruptOnlyAfterExecution("com.example.plugin_a", "unknown") {
		t.Fatal("未知条目应不放行（保守通知）")
	}
	if l.InterruptOnlyAfterExecution("com.example.other", "main") {
		t.Fatal("未加载插件应不放行（保守通知）")
	}

	// 换版失效：卸载（进程表摘除）后查询面按未加载保守放行——旧判断不残留
	delete(l.processes, "com.example.plugin_a")
	if l.InterruptOnlyAfterExecution("com.example.plugin_a", "main") {
		t.Fatal("插件卸载后应不放行（换版/停用保守通知）")
	}
}

// TestApplyManifestDeclarationsCarriesInterruptContract interruptOnlyAfterExecution 声明自清单
// 原文逐字可达（条目级可选布尔，缺省 false=保守通知）
func TestApplyManifestDeclarationsCarriesInterruptContract(t *testing.T) {
	const raw = `{
	  "id": "com.example.plugin_a", "name": "插件甲", "version": "1.0.0", "contractVersion": 11,
	  "extensions": {
	    "workFetch": [
	      {"id": "main", "name": "主处理器", "interruptOnlyAfterExecution": true},
	      {"id": "aux", "name": "辅助条目"}
	    ]
	  },
	  "activation": {"type": 1}, "entryFile": "plugin.exe"
	}`
	info := &PluginInfo{PublicID: "com.example.plugin_a"}
	ApplyManifestDeclarations(info, parseManifest(t, raw))

	if len(info.WorkFetch) != 2 {
		t.Fatalf("workFetch 条目数 = %d, 期望 2", len(info.WorkFetch))
	}
	if !info.WorkFetch[0].InterruptOnlyAfterExecution {
		t.Error("main 条目应携带 interruptOnlyAfterExecution=true")
	}
	if info.WorkFetch[1].InterruptOnlyAfterExecution {
		t.Error("未声明条目应保持缺省 false（保守通知）")
	}
}
