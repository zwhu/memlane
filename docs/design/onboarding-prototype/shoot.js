// 首装向导原型的本地预览与截图自查（仅 Node 标准库 + 本机 playwright-core，零构建依赖）
//   预览：node docs/design/onboarding-prototype/shoot.js serve        → http://127.0.0.1:18795/docs/design/onboarding-prototype/
//   截图：node docs/design/onboarding-prototype/shoot.js [outDir]     → 浅/深双外观 @2x 关键状态，默认输出到本地忽略的过程目录
//   可选环境变量：THEMES=light,dark  ONLY=<截图名前缀>  BASE_URL=<已有服务地址>  PORT=18795
const path = require("path");
const fs = require("fs");
const http = require("http");

const REPO = path.resolve(__dirname, "../../..");
const PAGE = "/docs/design/onboarding-prototype/index.html";
const MIME = { ".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png", ".json": "application/json" };

function serve(port) {
  const server = http.createServer((req, res) => {
    let rel = decodeURIComponent(new URL(req.url, "http://x").pathname);
    if (rel.endsWith("/")) rel += "index.html";
    const file = path.resolve(REPO, "." + rel);
    if (!file.startsWith(REPO + path.sep) || /[\\/]\.local[\\/]/.test(file)) { res.writeHead(403); return res.end(); }
    fs.readFile(file, (err, buf) => {
      if (err) { res.writeHead(404); return res.end("not found"); }
      res.writeHead(200, { "Content-Type": MIME[path.extname(file)] || "application/octet-stream", "Cache-Control": "no-store" });
      res.end(buf);
    });
  });
  return new Promise(resolve => server.listen(port, "127.0.0.1", () => resolve(server)));
}

const shots = [
  ["01-scan-running", "stage=scan", p => p.waitForTimeout(1700)],
  ["02-scan-done", "stage=scan", p => p.waitForTimeout(2900)],
  ["03-scan-fail", "stage=scan&engine=fail", p => p.waitForTimeout(1600)],
  ["04-review", "stage=review", null],
  ["05-review-picked-drag", "stage=review", async p => { await p.click("[data-proj=memlane]"); await p.click("#pDrag"); await p.waitForTimeout(500); }],
  ["05b-review-history-on", "stage=review&history=on", null],
  ["06-review-proc-sheet", "stage=review", async p => { await p.click("[data-act=procSheet]"); await p.selectOption("[data-dcfg=model][data-id=codex]", "gpt-5.1-codex-mini"); await p.waitForTimeout(300); }],
  ["07-review-api-sheet", "stage=review&cli=none", async p => { await p.click("[data-act=procSheet]"); await p.click("[data-act=dadv]"); await p.waitForTimeout(300); }],
  ["08-review-files-sheet", "stage=review", async p => { await p.click("[data-act=filesSheet]"); await p.waitForTimeout(300); }],
  ["09-review-none", "stage=review&hosts=none&discover=none&cli=none", null],
  ["10-apply-running", "stage=apply&verify=slow", p => p.waitForTimeout(8400)],
  ["11-apply-fail", "stage=apply&verify=fail", p => p.waitForTimeout(8200)],
  ["12-apply-done", "stage=apply", p => p.waitForTimeout(8600)],
  ["12b-apply-history-async", "stage=apply&history=on", p => p.waitForTimeout(9000)],
  ["13-try-waiting", "stage=try", p => p.waitForTimeout(400)],
  ["14-try-processing", "stage=try&progress=processing", null],
  ["15-try-recalled", "stage=try&progress=recalled", p => p.waitForTimeout(700)],
  ["16-try-no-memory", "stage=try&progress=no_memory", null],
  ["17-try-memory-dialog", "stage=try&progress=ready", async p => { await p.click(".mem"); await p.waitForTimeout(400); }],
  ["18-app-coach", "stage=app", p => p.waitForTimeout(600)],
  ["18b-app-history-bg", "stage=app&history=on", async p => { await p.click("[data-act=coachEnd]"); await p.waitForTimeout(400); }],
  ["19-app-coach-2", "stage=app&progress=ready", async p => { await p.waitForTimeout(400); await p.click("[data-act=coachNext]"); await p.waitForTimeout(400); }],
  ["20-app-deferred", "stage=scan", async p => { await p.waitForTimeout(2900); await p.click("[data-act=defer]"); await p.waitForTimeout(400); await p.click("[data-act=coachEnd]"); }],
  ["21-app-settings", "stage=app&progress=recalled", async p => { await p.click("[data-act=coachEnd]"); await p.click(".side-foot [data-view=settings]:last-child"); await p.waitForTimeout(300); }],
];

(async () => {
  const mode = process.argv[2];
  const port = Number(process.env.PORT || 18795);
  if (mode === "serve") {
    await serve(port);
    console.log(`预览：http://127.0.0.1:${port}/docs/design/onboarding-prototype/（Ctrl+C 退出）`);
    return;
  }
  const pw = require(path.join(REPO, "web/official-graph/node_modules/.pnpm/playwright-core@1.58.2/node_modules/playwright-core"));
  let server = null;
  let base = process.env.BASE_URL;
  if (!base) { server = await serve(0); base = `http://127.0.0.1:${server.address().port}${PAGE}`; }
  const out = mode || path.join(REPO, "docs", "process", "onboarding-prototype-shots");
  fs.mkdirSync(out, { recursive: true });
  const browser = await pw.chromium.launch({ channel: "chrome" });
  const errors = [];
  for (const theme of (process.env.THEMES || "light,dark").split(",")) {
    const page = await browser.newPage({ viewport: { width: 1240, height: 880 }, deviceScaleFactor: 2 });
    page.on("pageerror", e => errors.push(`${theme}: ${e.message}`));
    page.on("console", m => { if (m.type() === "error") errors.push(`${theme}: ${m.text()}`); });
    page.on("requestfailed", r => errors.push(`${theme}: 请求失败 ${r.url()}`));
    page.on("response", r => { if (r.status() >= 400) errors.push(`${theme}: HTTP ${r.status()} ${r.url()}`); });
    for (const [name, q, act] of shots.filter(s => !process.env.ONLY || s[0].startsWith(process.env.ONLY))) {
      await page.goto(`${base}?theme=${theme}&${q}`);
      await page.evaluate(() => document.fonts.ready);
      await page.waitForTimeout(450);
      if (act) await act(page);
      await page.waitForTimeout(450);
      await page.locator("#win").screenshot({ path: path.join(out, `${theme}-${name}.png`) });
    }
    await page.close();
  }
  await browser.close();
  if (server) server.close();
  if (errors.length) { console.error([...new Set(errors)].join("\n")); process.exit(1); }
  console.log("ok", out);
})().catch(e => { console.error(e); process.exit(1); });
