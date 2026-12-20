// UI verification for the Go v2.0 frontend.
// Usage: node scripts/ui_check.mjs [baseURL] [sessionCookie]
import { chromium } from 'playwright';

const base = process.argv[2] || 'http://127.0.0.1:8300';
const cookie = process.argv[3] || '';
const results = [];
const check = (name, ok, detail = '') => {
  results.push({ name, ok, detail });
  console.log(`${ok ? '[ OK ]' : '[ERR]'} ${name}${detail ? ' — ' + detail : ''}`);
};

const browser = await chromium.launch();
const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
if (cookie && cookie.includes('=')) {
  const [name, ...rest] = cookie.split('=');
  await ctx.addCookies([{ name, value: rest.join('='), url: base }]);
}
const page = await ctx.newPage();
const consoleErrors = [];
page.on('console', (m) => { if (m.type() === 'error') consoleErrors.push(m.text()); });
page.on('pageerror', (e) => consoleErrors.push('pageerror: ' + e.message));

await page.goto(base, { waitUntil: 'networkidle', timeout: 20000 });
await page.waitForTimeout(1500);

// 1. nav tabs
const navTexts = await page.$$eval('.nav a', (els) => els.map((e) => e.textContent.trim()));
check('左侧导航 4 个标签', navTexts.length === 4, navTexts.join(' / '));

// 2. overview pipeline steps: either the compact "已核对完成" card (all ready)
//    or the 3-step pipeline (① 群晖图库 / ② Google 云端 / ③ 待传 / 待下清单)
const steps = await page.$$eval('.pipe-step b', (els) => els.map((e) => e.textContent.trim()));
const compact = await page.$('#ov-pipe .pipe-compact');
const threeStep = steps.length === 3 && steps[0].includes('群晖图库') && steps[1].includes('Google') && steps[2].includes('待传');
check('概览流程（已核对完成 或 三步）', threeStep || !!compact, threeStep ? steps.join(' | ') : '紧凑卡片');

// 3. top-right button copy
const mainBtn = await page.$('.refresh-btn');
const btnText = mainBtn ? (await mainBtn.textContent()).trim() : '';
check('右上按钮文案纯净', btnText === '刷新索引' || btnText === '正在刷新…', `按钮="${btnText}"`);
const dropdown = await page.$('#pipe-menu');
check('已移除下拉菜单', dropdown === null, dropdown ? '仍存在 #pipe-menu' : '无下拉菜单');

// 4/5. settings: google sync button + synology sync button
await page.click('.nav a[data-v="settings"]');
await page.waitForTimeout(1500);
const gphotosBtn = await page.$('[data-act="gphotos-sync"]');
check('Google 立即同步按钮', !!gphotosBtn, gphotosBtn ? (await gphotosBtn.textContent()).trim() : '缺失');
const synoBtn = await page.$('[data-act="syno-sync"]');
check('群晖立即同步索引按钮', !!synoBtn, synoBtn ? (await synoBtn.textContent()).trim() : '缺失');

// 6. upload page album controls
await page.click('.nav a[data-v="upload"]');
await page.waitForTimeout(1500);
const albumMode = await page.$('[data-set="album_mode"]');
const albumName = await page.$('[data-set="album"]');
check('上传页相册模式', !!albumMode);
check('上传页相册名', !!albumName);

// 7. tab switching never shows 加载中
let sawLoading = false;
for (const v of ['overview', 'upload', 'download', 'settings', 'overview']) {
  await page.click(`.nav a[data-v="${v}"]`);
  await page.waitForTimeout(250);
  const loading = await page.$('#main .loading');
  if (loading) sawLoading = true;
}
check('切页无「加载中…」阻塞', !sawLoading);

// 8. console errors
check('无 JS 控制台错误', consoleErrors.length === 0, consoleErrors.slice(0, 3).join(' | '));

await page.screenshot({ path: '/tmp/ui-overview.png', fullPage: false });
await browser.close();

const failed = results.filter((r) => !r.ok).length;
console.log(`\nUI CHECK: ${results.length - failed}/${results.length} passed`);
process.exit(failed ? 1 : 0);
