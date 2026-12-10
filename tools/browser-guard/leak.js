// leak.js —— 模拟 agent 在共享浏览器里开了一堆页、任务结束却没关。
//
// 关键细节：页必须开在**默认上下文**（browser.contexts()[0]）里。
// 之前用 newContext() 造泄漏是假的 —— Chrome 在创建它的 CDP 客户端断开时
// 会连带销毁那个 incognito 上下文，于是「客户端一死，页自己就没了」，
// 测出来的泄漏是 0，回收机制看着正常其实从没被验证过。
// 默认上下文里的页不会随客户端断开而消失，这才是真正会累积的那种泄漏。
//
// 用法: NODE_PATH=$(npm root -g) node leak.js <port> <n> [keep]
const { chromium } = require('playwright');

(async () => {
  const port = process.argv[2] || '9222';
  const n = parseInt(process.argv[3] || '5', 10);
  const keep = process.argv[4] === 'keep';
  const browser = await chromium.connectOverCDP(`http://127.0.0.1:${port}`);
  const ctx = browser.contexts()[0];   // 默认上下文：断开后页还在
  const pages = [];
  for (let i = 0; i < n; i++) {
    const p = await ctx.newPage();
    await p.goto('about:blank');
    pages.push(p);
  }
  console.log(`leak: 在默认上下文开了 ${pages.length} 个页，一个都没关`);
  if (!keep) {
    await browser.close();   // 只断开连接，页留在浏览器里 —— 这就是泄漏
  }
})().catch((e) => {
  console.error('leak ERROR', e.message);
  process.exit(1);
});
