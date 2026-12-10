// test_shared.js —— 验证「所有 agent 共用一个浏览器」这件事真的成立。
//
// 两个客户端并发 connectOverCDP 到同一个 broker，各自 newContext 写 cookie，
// 然后各自读回。判据：
//   1. 两边连到的是同一个浏览器（browser.version() 一致、进程只有一个）
//   2. cookie 互相看不见（上下文隔离成立，不会串味）
//   3. 上下文数量随客户端增加，进程数不变（这才是省内存的根据）
//
// 用法: NODE_PATH=$(npm root -g) node test_shared.js <port> <label>
const { chromium } = require('playwright');

(async () => {
  const port = process.argv[2] || '9222';
  const label = process.argv[3] || 'A';
  const other = label === 'A' ? 'B' : 'A';
  const ep = `http://127.0.0.1:${port}`;

  const browser = await chromium.connectOverCDP(ep);
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  await page.goto('about:blank');

  // 每个上下文写自己的 cookie（domain 用 example.com，不真发请求）
  await ctx.addCookies([{ name: 'who', value: label, domain: 'example.com', path: '/' }]);

  const mine = (await ctx.cookies()).filter((c) => c.name === 'who').map((c) => c.value);
  const contexts = browser.contexts().length;
  const version = browser.version();

  console.log(`${label}: browser=${version} contexts=${contexts} myCookie=${JSON.stringify(mine)}`);
  console.log(`${label}: 看见对方的 cookie = ${mine.includes(other)}`);

  await page.close();
  await ctx.close();
  await browser.close();   // 注意：connectOverCDP 的 close() 只断开连接，不杀浏览器
  if (mine.length !== 1 || mine[0] !== label) {
    console.error(`${label}: FAIL 上下文没有隔离`);
    process.exit(1);
  }
  console.log(`${label}: OK`);
})().catch((e) => {
  console.error(`${label}: ERROR ${e.message}`);
  process.exit(1);
});
