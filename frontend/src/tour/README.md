# 前端向导接入

在 [definitions.ts](definitions.ts) 的 `builtinTours` 中添加或修改向导。[main.ts](../main.ts) 启动时注册内置向导并读取完成状态。[向导状态模块](../store/UseTourCenterStore.ts) 负责步进、路由和就绪等待，[TourOverlay](../components/tour/TourOverlay.vue) 统一渲染气泡，[TourCenterPanel](../components/tour/TourCenterPanel.vue) 提供启动和重置入口。业务页面负责注册高亮目标和定位数据，所有 `el-tour` 步骤由 `TourOverlay` 渲染。

## 添加向导

在 `builtinTours` 中加一项。完整字段见 [TourDefinition.ts](../model/tour/TourDefinition.ts)。

```ts
{
  id: 'settings-intro',
  name: '设置入门',
  description: '了解资源库设置',
  steps: [
    {
      target: { route: 'settings' },
      title: '资源库设置',
      description: '这里可以设置资源库的根目录。',
    },
  ],
}
```

- `id` 用 kebab-case，发布后保持稳定。完成状态按 ID 存在 `settings.tour.completed`。
- `target.route` 使用路由注册名，与页面在 SlotRegistry 的 `viewId` 一致。
- 省略 `targetKey` 时气泡居中。高亮已有元素时，在定义里填已注册的 key，例如 `settings.workdirInput`。新增目标时，在页面里通过 [useTourTargets](../composables/useTourTargets.ts) 注册同一个 key，命名用 `{viewId}.{element}`。

```vue
<script setup lang="ts">
import { ref } from 'vue'
import { useTourTargets } from '@renderer/composables/useTourTargets'

const myButton = ref()
const { register } = useTourTargets()
register('taskManage.myButton', myButton)
</script>

<template>
  <el-button ref="myButton">我的按钮</el-button>
</template>
```

`useTourTargets` 接受原生元素或组件实例的引用，页面卸载时自动注销。

## 跨页定位数据

需要进入页面后定位具体数据时，在步骤定义里提供 `data`，例如 `{ kind: 'tag', tagId: 123, scope: 'local' }`。目标页面用 [useTourReady](../composables/useTourReady.ts) 在挂载时读取 `ctx.data`，完成查询和滚动后由组合式函数报告就绪。已有页面需要处理同页连续定位时，要考虑这个回调只在挂载时执行。

引擎先执行可选的 `onEnterPage`，再为非 `none` 的数据步骤登记就绪等待，随后切换路由、等待目标元素、等待就绪信号，最后显示气泡。目标元素等待最多 3 秒，找不到时气泡居中。就绪等待也有 3 秒超时。

## 验证行为

- 在 `frontend` 运行 `yarn build`，确认路由名、目标 key 以及数据步骤的就绪回调已配对。
- 从向导中心启动，逐步确认气泡位置和数据定位，检查下一步、上一步、跳过和完成。上一步只回退索引，路由和 `onEnterPage` 保持当前状态。
- 导航按钮由 `TourOverlay` 渲染。遮罩关闭触发跳过，跳过与完成都会写入完成记录。重测已有向导时先在向导中心重置。
