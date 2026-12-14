# Memlane 图标

2026-11-21 选定「融合 H1 · 暖褐满幅探头左歪抱石」海獭品牌体系：

- `memlane-icon.png`：1024 × 1024 透明边缘 macOS 超椭圆主图标（深炭磨砂底 + 哑光软陶海獭 + 怀中发光 `#7C86E8` 记忆卵石）；MyGo 打包及 `cmd/memlane dev` 自动生成多尺寸 `AppIcon.icns`。
- `app/brand_icons/sidebar_brand.png` (`D1`)：512 × 512 高清透明去底抠图版「融合 H1」（由 1024 × 1024 `memlane-icon.png` 抗锯齿羽化去底导出），用于首装欢迎页（`72×72`）、试一下页（`44×44`）、主窗口左上角侧栏（`20×20`）与托盘弹层顶栏（`18×18`），在 `@2x`/`@3x` Retina 屏下均保持锐利无黑边。
- `app/brand_icons/tray_*.png` (`H1-C`)：5 套 32 × 32 (`@2x` Retina) 清瘦歪头海獭剪影（正常态为纯黑模板图，提醒/异常态保持本体纯色并在右下角带透明隔离环琥珀/红状态圆点）。
- `memlane-mark.svg`：单色海獭矢量参考标志（`currentColor` 着色）。

构建配置在 `mygo.json`；`sh scripts/devtool.sh build-release` 与 `cmd/memlane dev` 均从 `memlane-icon.png` 生成应用包图标。
