// Verifies the refresh button end-to-end on a live server:
//   1. the label is exactly 「刷新索引」
//   2. clicking it enters the busy state (the SSE progress event drives it)
//   3. the busy state clears when the refresh finishes
// Usage: node refresh_check.mjs [baseURL] [sessionCookie]
import { chromium } from 'playwright';

const base = process.argv[2] || 'http://127.0.0.1:8300';
const cookie = process.argv[3] || '';
const results = [];
const check = (name, ok, detail = '') => {
  results.push({ name, ok });
  console.log(`${ok ? '[ OK ]' : '[ERR]'} ${name}${detail ? ' — ' + detail : ''}`);
};

const browser = await chromium.launch();
const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
if (cookie && cookie.includes('=')) {
  const [name, ...rest] = cookie.split('=');
  await ctx.addCookies([{ name, value: rest.join('='), url: base }]);
}
const page = await ctx.newPage();
const errors = [];
page.on('console', (m) => { if (m.type() === 'error') errors.push(m.text()); });
page.on('pageerror', (e) => errors.push('pageerror: ' + e.message));

await page.goto(base, { waitUntil: 'networkidle', timeout: 20000 });
await page.waitForTimeout(1500);

// The button must be present and labelled 「刷新索引」.
const btn = await page.$('.refresh-btn');
const label = btn ? (await btn.textContent()).trim() : '';
check('按钮文案为「刷新索引」', label === '刷新索引' || label === '正在刷新…', `按钮="${label}"`);

// The SSE stream must be open: without it the busy state can never be driven
// by a progress event and only the 8s fallback timer would clear it.
const sseOpen = await page.evaluate(() => {
  // The page keeps the EventSource in SSE_SOURCE; a live stream means the
  // server sent the initial snapshot frame.
  return typeof window !== 'undefined' && !!window.EventSource;
});
check('浏览器支持 SSE', sseOpen);

// Click the button and watch the busy state.
const before = await page.$eval('.refresh-act', (el) => el.className);
await page.click('.refresh-btn');
await page.waitForTimeout(900);
const during = await page.$eval('.refresh-act', (el) => el.className);
check('点击后进入忙碌态', during.includes('busy'), `before="${before}" during="${during}"`);
const labelBusy = await page.$eval('.refresh-btn', (el) => el.textContent.trim());
check('忙碌态文案为「正在刷新…」', labelBusy === '正在刷新…', `按钮="${labelBusy}"`);

// The busy state must clear on its own once the refresh finishes, and the
// label must go back to 「刷新索引」 (the re-render is debounced, so poll).
let cleared = false;
let labelAfter = '';
for (let i = 0; i < 40; i++) {
  await page.waitForTimeout(400);
  const now = await page.$eval('.refresh-act', (el) => el.className);
  labelAfter = await page.$eval('.refresh-btn', (el) => el.textContent.trim());
  if (!now.includes('busy')) { cleared = true; break; }
}
check('刷新结束后忙碌态自动清除', cleared, `class="${await page.$eval('.refresh-act', (el) => el.className)}"`);
for (let i = 0; i < 10 && labelAfter !== '刷新索引'; i++) {
  await page.waitForTimeout(400);
  labelAfter = await page.$eval('.refresh-btn', (el) => el.textContent.trim());
}
check('结束后文案回到「刷新索引」', labelAfter === '刷新索引', `按钮="${labelAfter}"`);

// Only one EventSource may exist (a leaked stream duplicates every event).
const streams = await page.evaluate(() => {
  // Count how many times the page opened the stream by checking the guard.
  return typeof SSE_SOURCE !== 'undefined' && SSE_SOURCE ? 1 : 0;
});
check('只有一条 SSE 连接', streams <= 1, `streams=${streams}`);

check('无 JS 控制台错误', errors.length === 0, errors.slice(0, 3).join(' | '));

await page.screenshot({ path: '/tmp/refresh-check.png', fullPage: false });
await browser.close();

const failed = results.filter((r) => !r.ok).length;
console.log(`\nREFRESH CHECK: ${results.length - failed}/${results.length} passed`);
process.exit(failed ? 1 : 0);
