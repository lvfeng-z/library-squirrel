import { getCurrentScope, onScopeDispose } from 'vue'

// 视口内浮层定位共用配置
// 以 Wails 窗口内 WebView 的可视区为唯一边界：靠近窗口四边时翻转展开方向，放不下时向窗口内位移，
// 全部收在安全边距内。Element Plus 浮层默认以触发元素的裁剪祖先（滚动容器）为防溢出边界，滚动容器
// 内触发项的浮层位置会被容器边界压住；默认 absolute 定位又把文档滚动量混进定位坐标系。本配置把
// 边界显式定为视口（文档根元素矩形与视口根边界求交后恰好只剩可视区），并采用固定定位（视口坐标系）。

/** 浮层与可视区边缘的保留距离（px） */
export const VIEWPORT_POPPER_SAFE_MARGIN_PX = 8

/** 浮层与触发项之间定位间距（popper offset + 箭头）的估算值（px）；有实测气泡矩形时以实测为准 */
export const VIEWPORT_POPPER_GAP_ESTIMATE_PX = 12

/** 可操作内容区最小高度（px）：展开侧放不下该高度时，气泡整体位移进窗口、按视口实际可用矩形限制 */
export const VIEWPORT_POPPER_MIN_OPERABLE_HEIGHT_PX = 96

/** 气泡外壳纵向占用（内容区内边距与边框）的兜底估算（px）；有实测气泡矩形时以实测差值为准 */
export const VIEWPORT_POPPER_SHELL_ESTIMATE_PX = 24

/**
 * 退出关闭的重发间隔（ms）。关闭动作可能被浮层库的悬停保持机制取消（如 el-menu 的
 * mouseInChild 在弹层移动到指针下时被重新置位），间隔需大于其收起时序，重发直到浮层隐藏。
 */
export const VIEWPORT_POPPER_EXIT_CLOSE_REDISPATCH_MS = 400

/** Element Plus 浮层 popper-options 的结构子集（透传给 popper.js） */
export interface ViewportPopperOptions {
  strategy: 'fixed'
  modifiers: { name: string; options?: Record<string, unknown> }[]
}

/**
 * 生成让浮层留在可视区内的 popper-options，供支持 popper-options 的 Element Plus 浮层
 * （el-popover、el-tooltip 等）使用：固定定位 + 视口边界的防溢出与翻转，安全边距内收拢。
 * Element Plus 会把使用者传入的 modifiers 追加在其默认 modifiers 之后，同名修饰符按
 * popper.js 的合并规则取后者，故本配置的防溢出与翻转覆盖组件默认行为。
 * @param fallbackPlacements 防溢出翻转的候选方向，缺省交给 popper.js 默认规则
 */
export function buildViewportPopperOptions(fallbackPlacements?: string[]): ViewportPopperOptions {
  const boundaryOptions = {
    // 文档根元素矩形覆盖整个文档，与视口根边界求交后边界恰好只剩可视区，
    // 滚动容器（表格滚动区、侧栏滚动区）不再参与边界收窄
    boundary: document.documentElement,
    rootBoundary: 'viewport' as const,
    padding: VIEWPORT_POPPER_SAFE_MARGIN_PX
  }
  return {
    strategy: 'fixed',
    modifiers: [
      // 主轴与纵轴都收拢：翻转空间不足时先在原方向上向窗口内位移
      { name: 'preventOverflow', options: { ...boundaryOptions, mainAxis: true, altAxis: true } },
      { name: 'flip', options: { ...boundaryOptions, fallbackPlacements } }
    ]
  }
}

/**
 * 按翻转后的展开方向计算气泡内容区的最大高度（px）。读取浮层实际落位方向
 * （data-popper-placement，flip 后的最终方向），扣除安全边距、定位间距（箭头 + offset）
 * 与气泡外壳占用；当前展开侧放不下可操作内容（flip 已在两侧中择优）时，按视口整列安全区
 * 返回上限——此时气泡允许向窗口内进一步位移，由修正循环钉在安全边距处。
 * 上限与内容自然高度无关：空间充足时返回值大于内容高度，max-height 不产生约束（无内部滚动）。
 */
export function computeViewportPopperMaxHeight(input: {
  /** 浮层实际落位方向（data-popper-placement），未定位时传 null */
  placement: string | null | undefined
  /** 触发项矩形（取 top/bottom） */
  triggerRect: Pick<DOMRect, 'top' | 'bottom'>
  /** 气泡矩形（已定位且可见时传入，用于实测定位间距与外壳占用）；未定位传 null */
  popperRect?: Pick<DOMRect, 'top' | 'bottom' | 'height'> | null
  viewportHeight: number
  /** 气泡外壳纵向占用实测值（气泡高度 - 内容区高度），缺省用估算值 */
  shellExtraPx?: number
}): number {
  const margin = VIEWPORT_POPPER_SAFE_MARGIN_PX
  const placement = (input.placement ?? '').toLowerCase()
  const triggerRect = input.triggerRect
  const popperRect = input.popperRect ?? null
  // 定位间距：有实测气泡矩形时按方向实测（防溢出位移会压缩间距，钳到 0），未定位时用估算值
  let gap = VIEWPORT_POPPER_GAP_ESTIMATE_PX
  if (popperRect !== null && popperRect.height > 0) {
    if (placement.startsWith('bottom')) gap = Math.max(0, popperRect.top - triggerRect.bottom)
    else if (placement.startsWith('top')) gap = Math.max(0, triggerRect.top - popperRect.bottom)
    else gap = 0
  }
  const shell = Math.max(0, Math.round(input.shellExtraPx ?? VIEWPORT_POPPER_SHELL_ESTIMATE_PX))
  const fullColumn = Math.max(0, input.viewportHeight - 2 * margin)
  let bubbleCap: number
  if (placement.startsWith('top')) {
    bubbleCap = triggerRect.top - gap - margin
  } else if (placement.startsWith('bottom')) {
    bubbleCap = input.viewportHeight - margin - (triggerRect.bottom + gap)
  } else {
    // left/right：气泡在触发项侧方，纵向按整列安全区计
    bubbleCap = fullColumn
  }
  if (bubbleCap < VIEWPORT_POPPER_MIN_OPERABLE_HEIGHT_PX + shell) {
    bubbleCap = fullColumn
  }
  return Math.max(VIEWPORT_POPPER_MIN_OPERABLE_HEIGHT_PX, Math.round(bubbleCap - shell))
}

/** 修正循环的跟随目标 */
export interface ViewportPopperKeeperTarget {
  /** 浮层锚点（触发元素） */
  triggerEl: HTMLElement
  /** 浮层根元素；缺省表示浮层定位由浮层库自身负责，只走退出关闭路径 */
  popperElOf?: () => HTMLElement | null
  /** 触发元素所属滚动容器，缺省只按视口判断退出 */
  scrollContainerOf?: () => HTMLElement | null
  /** 触发元素完全退出滚动区/视口/文档时的关闭动作 */
  close: () => void
  /** 每帧附加复核钩子（仅对在册目标调用）：派生尺寸（如内容区最大高度）随翻转/缩放在此重算 */
  onFrame?: () => void
}

/**
 * 触发元素已完全退出可视区或所属滚动区（元素脱离文档视为退出）。
 * 与边界尚有 1px 接触即算仍在区内。
 */
export function isPopperTriggerExited(triggerEl: HTMLElement, scrollContainerEl?: HTMLElement | null): boolean {
  if (!triggerEl.isConnected) return true
  const rect = triggerEl.getBoundingClientRect()
  const fullyOutside = (bounds: { left: number; top: number; right: number; bottom: number }): boolean =>
    rect.right <= bounds.left || rect.left >= bounds.right || rect.bottom <= bounds.top || rect.top >= bounds.bottom
  if (fullyOutside({ left: 0, top: 0, right: window.innerWidth, bottom: window.innerHeight })) return true
  if (scrollContainerEl != null) {
    return fullyOutside(scrollContainerEl.getBoundingClientRect())
  }
  return false
}

// 摆放意图锚点：浮层相对触发项的偏移与方向记录，滚动跟随沿用浮层库的展开方向决策
interface FollowState {
  anchor: { dx: number; dy: number } | null
  placement: string | null
}

/**
 * 跟随型浮层修正循环。供无法注入 popper-options 的浮层（el-sub-menu 弹层）使用：
 * 每帧把浮层放回「触发项 + 初始摆放偏移」的位置并收拢进视口安全区——触发项在其滚动区内
 * 移动时浮层跟随，越界偏移被拉回；触发项完全退出滚动区/视口/文档时执行目标的关闭动作；
 * 目标撤除后浮层仍可见（收起动画/隐藏时序未走完）期间继续修正，保证关闭过渡中的矩形留在
 * 窗口内。修正只改浮层根元素的 left/top，不碰 transform，避免打断浮层的展开/收起过渡动画。
 * 修正固定在每帧渲染前执行：rAF 回调恒在本帧定时任务之后、绘制之前运行，与浮层库自身的
 * 滚动重定位（定时防抖触发）互不抢写。
 */
export function useViewportPopperKeeper() {
  const requested = new Set<ViewportPopperKeeperTarget>()
  // 已撤除但浮层仍可见的目标：关闭过渡期间继续修正与重发关闭，浮层隐藏后移除
  const closing = new Set<ViewportPopperKeeperTarget>()
  const followStates = new WeakMap<HTMLElement, FollowState>()
  const lastCloseAt = new WeakMap<ViewportPopperKeeperTarget, number>()
  let rafId = 0

  /** 替换监视目标集合；替换后先跑一遍同步修正，展开首帧在绘制前即收拢，不等下一帧 */
  function sync(nextTargets: ViewportPopperKeeperTarget[]): void {
    const next = new Set(nextTargets)
    for (const target of requested) {
      if (!next.has(target)) closing.add(target)
    }
    requested.clear()
    nextTargets.forEach((target) => requested.add(target))
    for (const target of closing) {
      if (requested.has(target)) closing.delete(target)
    }
    runPass()
    ensureLoop()
  }

  /** 停止循环并清空全部目标（所属作用域销毁时自动调用） */
  function stop(): void {
    if (rafId !== 0) {
      cancelAnimationFrame(rafId)
      rafId = 0
    }
    requested.clear()
    closing.clear()
  }

  function ensureLoop(): void {
    if (rafId !== 0) return
    rafId = requestAnimationFrame(tick)
  }

  function tick(): void {
    rafId = 0
    runPass()
    if (requested.size > 0 || closing.size > 0) {
      rafId = requestAnimationFrame(tick)
    }
  }

  function runPass(): void {
    for (const target of [...requested, ...closing]) {
      if (!target.triggerEl.isConnected) {
        requested.delete(target)
        closing.delete(target)
        continue
      }
      // 在册目标每帧复核派生尺寸（关闭过渡期的已撤除目标不再重算）
      if (requested.has(target)) target.onFrame?.()
      const exited = isPopperTriggerExited(target.triggerEl, target.scrollContainerOf?.() ?? null)
      // 关闭按节流重发（含已撤除目标）：关闭动作可能被浮层库的悬停保持取消，
      // 持续重发直到浮层真正隐藏；与指针位置无关，只看触发项是否退出
      const now = performance.now()
      if (exited && now - (lastCloseAt.get(target) ?? 0) >= VIEWPORT_POPPER_EXIT_CLOSE_REDISPATCH_MS) {
        lastCloseAt.set(target, now)
        target.close()
      }
      const popperEl = target.popperElOf?.() ?? null
      if (popperEl === null || isPopperElementHidden(popperEl)) {
        // 撤除目标的浮层已不可见 = 收起过程走完，就此收尾；在册目标保持监视（弹层可能稍后才出现）
        if (!requested.has(target)) closing.delete(target)
        continue
      }
      followViewport(target, popperEl)
    }
  }

  function followViewport(target: ViewportPopperKeeperTarget, popperEl: HTMLElement): void {
    const triggerRect = target.triggerEl.getBoundingClientRect()
    // 布局矩形（过渡帧稳定）：scale 过渡的缩放盒会让钳制基准被低估，允许布局盒越窗且落定后无人拉回
    const popperRect = popperLayoutRect(popperEl)
    const placement = popperEl.getAttribute('data-popper-placement')
    // 浮层库尚未完成首次定位（无方向标记或零尺寸）时不介入，避免以未定位矩形为摆放意图
    if (placement === null || popperRect.width === 0 || popperRect.height === 0) return
    let state = followStates.get(target.triggerEl)
    if (state === undefined) {
      state = { anchor: null, placement: null }
      followStates.set(target.triggerEl, state)
    }
    if (state.anchor === null || placement !== state.placement) {
      state.anchor = { dx: popperRect.left - triggerRect.left, dy: popperRect.top - triggerRect.top }
      state.placement = placement
    }
    // 目标位 = 触发项当前位置 + 摆放意图偏移，再收拢进视口安全区；放不下完整浮层时左上角钉在边距处。
    const desiredLeft = triggerRect.left + state.anchor.dx
    const desiredTop = triggerRect.top + state.anchor.dy
    // 钳制高度取视觉高度与内容完整高度的较大者（保守钳）：展开/收起过渡中绘制高度会在本帧
    // 写入后随动画继续长高（height 过渡与 transform 缩放均如此），按视觉高度钳会出现
    // 「本帧自洽、绘制帧越界」的过渡帧窗口——弹层底缘瞬态越过视口底使文档滚动条闪现
    // （菜单弹层为 absolute 定位，越界直接计入文档滚动范围）。按内容完整高度钳制后，
    // 任何绘制帧的底缘都不越过视口底；动画落定后两值相等，钳位恢复锚点意图位。
    const guardHeight = Math.max(popperRect.height, popperEl.scrollHeight)
    const shift = clampShiftIntoViewportSafeArea(desiredLeft, desiredTop, popperRect.width, guardHeight)
    // 位移差写回当前定位值（绝对/固定定位两种坐标系下偏移量同值平移）
    const baseLeft = readInlinePx(popperEl, 'left') ?? popperRect.left
    const baseTop = readInlinePx(popperEl, 'top') ?? popperRect.top
    popperEl.style.left = `${Math.round(baseLeft + (desiredLeft + shift.dx - popperRect.left))}px`
    popperEl.style.top = `${Math.round(baseTop + (desiredTop + shift.dy - popperRect.top))}px`
  }

  if (getCurrentScope() !== null) {
    onScopeDispose(stop)
  }

  return { sync, stop }
}

/** 把视口内矩形收拢进安全区所需的位移（已在安全区内时为 0） */
function clampShiftIntoViewportSafeArea(
  left: number,
  top: number,
  width: number,
  height: number
): { dx: number; dy: number } {
  const margin = VIEWPORT_POPPER_SAFE_MARGIN_PX
  const maxLeft = Math.max(window.innerWidth - margin - width, margin)
  const maxTop = Math.max(window.innerHeight - margin - height, margin)
  return {
    dx: Math.min(Math.max(left, margin), maxLeft) - left,
    dy: Math.min(Math.max(top, margin), maxTop) - top
  }
}

/** 浮层元素当前不可见（内联隐藏或零尺寸） */
function isPopperElementHidden(el: HTMLElement): boolean {
  if (el.style.display === 'none') return true
  const rect = el.getBoundingClientRect()
  return rect.width === 0 && rect.height === 0
}

/**
 * 浮层的布局矩形：内联定位值 + offset 偏移尺寸。打开/收起的 scale 过渡会改写
 * getBoundingClientRect 的返回（过渡缩放后的盒子，比布局盒小且随动画变化），以它做钳制、
 * 锚点或尺寸测量会让布局盒停在安全区外（过渡期越窗、落定后无人拉回）。内联 left/top 与
 * offset 宽高不受 transform 影响——任何过渡帧下都是稳定的布局几何。
 */
export function popperLayoutRect(popperEl: HTMLElement): {
  left: number
  top: number
  right: number
  bottom: number
  width: number
  height: number
} {
  const rect = popperEl.getBoundingClientRect()
  const top = readInlinePx(popperEl, 'top') ?? rect.top
  const left = readInlinePx(popperEl, 'left') ?? rect.left
  return {
    left,
    top,
    // 布局盒四缘：布局底/右缘 = 内联定位 + offset 尺寸（不受 transform 过渡缩放影响）。
    // computeViewportPopperMaxHeight 的 top 方向分支要读布局底缘扣定位间距——缺 bottom 会让
    // 间距算式得 NaN 并沿 cap 计算链传播（maxHeight 变 NaN 被浏览器忽略=上限失效）。
    right: left + (popperEl.offsetWidth || rect.width),
    bottom: top + (popperEl.offsetHeight || rect.height),
    width: popperEl.offsetWidth || rect.width,
    height: popperEl.offsetHeight || rect.height
  }
}

/** 浮层可用（作为修正/测量目标）：未内联隐藏且已布局出非零尺寸 */
export function isPopperElementUsable(el: HTMLElement): boolean {
  if (el.style.display === 'none') return false
  return !(el.offsetWidth === 0 && el.offsetHeight === 0)
}

/** 读取浮层根元素的内联定位值（无内联值时返回 null） */
function readInlinePx(el: HTMLElement, property: 'left' | 'top'): number | null {
  const parsed = Number.parseFloat(el.style[property])
  return Number.isNaN(parsed) ? null : parsed
}
