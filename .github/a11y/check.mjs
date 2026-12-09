// Automated accessibility checks for docs/ (the GitHub Pages site).
//
// Every page is scanned with axe-core against WCAG 2.0/2.1/2.2 A and AA plus
// axe best practices, in light and dark color modes, at desktop and 320px
// (reflow) widths. A keyboard check confirms the skip link is the first tab
// stop and moves focus to the main landmark.
//
// Usage: CHROME_PATH=/path/to/chrome npm run check
import { createServer } from "node:http";
import { readFile, readdir } from "node:fs/promises";
import { extname, join, normalize, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { createRequire } from "node:module";
import puppeteer from "puppeteer-core";

const require = createRequire(import.meta.url);
const axeSource = await readFile(require.resolve("axe-core/axe.min.js"), "utf8");
const root = resolve(fileURLToPath(new URL("../../docs/", import.meta.url)));
const types = { ".html": "text/html", ".css": "text/css", ".txt": "text/plain" };

const server = createServer(async (req, res) => {
  const path = normalize(decodeURIComponent(new URL(req.url, "http://x").pathname)).replace(/^[/\\]+/, "");
  const file = join(root, path || "index.html");
  if (!file.startsWith(root)) {
    res.writeHead(403).end();
    return;
  }
  try {
    const body = await readFile(file);
    res.writeHead(200, { "content-type": types[extname(file)] ?? "application/octet-stream" }).end(body);
  } catch {
    res.writeHead(404).end();
  }
});
await new Promise((ok) => server.listen(0, "127.0.0.1", ok));
const base = `http://127.0.0.1:${server.address().port}/`;

const executablePath = process.env.CHROME_PATH;
if (!executablePath) {
  console.error("Set CHROME_PATH to a Chrome or Chromium executable.");
  process.exit(2);
}
const browser = await puppeteer.launch({ executablePath, args: ["--no-sandbox"] });

const pages = (await readdir(root)).filter((f) => f.endsWith(".html")).sort();
const tags = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa", "best-practice"];
const variants = [];
for (const scheme of ["light", "dark"]) {
  for (const viewport of [{ width: 1280, height: 800 }, { width: 320, height: 640 }]) {
    variants.push({ scheme, viewport });
  }
}

let failures = 0;
for (const name of pages) {
  for (const { scheme, viewport } of variants) {
    const page = await browser.newPage();
    await page.setViewport(viewport);
    await page.emulateMediaFeatures([{ name: "prefers-color-scheme", value: scheme }]);
    await page.goto(base + name, { waitUntil: "load" });
    await page.addScriptTag({ content: axeSource });
    const result = await page.evaluate((runOnly) => window.axe.run(document, { runOnly: { type: "tag", values: runOnly } }), tags);
    const label = `${name} [${scheme}, ${viewport.width}px]`;
    // "Needs review" results are failures too: the site must be fully
    // machine-verifiable, as pa11y also reports them as errors.
    const problems = [...result.violations, ...result.incomplete.map((v) => ({ ...v, impact: "needs review" }))];
    if (problems.length) {
      failures += problems.length;
      for (const v of problems) {
        console.error(`✗ ${label} ${v.id} (${v.impact}): ${v.help}`);
        for (const node of v.nodes.slice(0, 5)) {
          console.error(`    ${node.target.join(" ")}\n      ${(node.failureSummary ?? node.any.map((c) => c.message).join("; ")).replace(/\n/g, "\n      ")}`);
        }
      }
    } else {
      console.log(`✓ ${label}: ${result.passes.length} axe rules passed`);
    }

    if (scheme === "light" && viewport.width === 1280) {
      await page.keyboard.press("Tab");
      const skip = await page.evaluate(() => {
        const el = document.activeElement;
        const box = el.getBoundingClientRect();
        return { href: el.getAttribute("href"), visible: box.width > 1 && box.height > 1 };
      });
      await page.keyboard.press("Enter");
      const focusedId = await page.evaluate(() => document.activeElement.id);
      if (skip.href !== "#content" || !skip.visible || focusedId !== "content") {
        failures++;
        console.error(`✗ ${label} keyboard: skip link must be the first visible tab stop and focus #content (got ${JSON.stringify({ ...skip, focusedId })})`);
      }
    }
    await page.close();
  }
}

await browser.close();
server.close();
if (failures) {
  console.error(`\n${failures} accessibility issue(s) found.`);
  process.exit(1);
}
console.log(`\nNo accessibility violations across ${pages.length} pages × ${variants.length} variants.`);
