// The one way a walk or check script opens the deployed site in Playwright (AGENTS.md, "Opening the deployed web app"):
// a context that holds Fleet's 24-hour site pass (docs/designs/fleet-project-access.md#site-passes), the session cookie of
// that one host and never its key, and output that never carries a credential. A
// Playwright error (a TimeoutError's call log, a response dump) can quote request headers and cookies, among them
// CF_Authorization; such a script prints only an error's first line, with Cookie, Authorization, CF-Access-* and
// CF_Authorization values redacted (redact), and an error nothing caught ends the process the same way (guardOutput).
import { execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';
import type { Browser, BrowserContext, BrowserContextOptions, Page } from 'playwright';

export const ORIGIN = new URL(process.env.FLEET_ORIGIN ?? 'https://fleet.ufobe.com').origin;

/** The first line of a message or error, with every credential value replaced by [redacted]. */
export function redact(e: unknown): string {
  return String((e as Error)?.message ?? e).split('\n')[0]
    // A header: its name, the separator, then the value up to the end of the line or the end of a quoted string.
    .replace(/((?:set-)?cookie|authorization|proxy-authorization|cf-access-[a-z-]+)(["']?\s*[:=]\s*["']?)[^\n"',}]+/gi, '$1$2[redacted]')
    // A Cloudflare Access cookie anywhere else.
    .replace(/(CF_Authorization|CF_AppSession|CF_Binding)=[^;\s"',}]+/g, '$1=[redacted]')
    .replace(/\b(bearer)\s+[A-Za-z0-9._~+/=-]+/gi, '$1 [redacted]')
    // The session itself, however it is quoted (a name/value pair, a URL): an Access session is a JSON Web Token.
    .replace(/\beyJ[\w-]+\.[\w-]+\.[\w-]+/g, '[redacted]');
}

/** An error nothing caught ends the process with its redacted first line instead of Node's full dump. */
export function guardOutput() {
  const stop = (e: unknown) => { console.error(`stopped: ${redact(e)}`); process.exit(1); };
  process.on('uncaughtException', stop);
  process.on('unhandledRejection', stop);
}

type Pass = { name: string; value: string; domain: string; path: string; expires: number; httpOnly: boolean; secure: boolean; sameSite: 'Lax' };

/** Fleet's pass for its own site. Fleet keeps and renews it, so every run asks; renew: the site refused the last one. */
export function sitePass(renew = false): Pass {
  const dir = mkdtempSync(join(tmpdir(), 'fleet-site-pass-'));
  try {
    const file = join(dir, 'state.json');
    execFileSync(process.env.FLEET_EXECUTOR ?? join(homedir(), 'releases/current/fleet-executor'),
      ['site-pass', 'fleet', 'web', '--out', file, ...(renew ? ['--renew'] : [])], { stdio: ['ignore', 'ignore', 'pipe'], encoding: 'utf8' });
    return JSON.parse(readFileSync(file, 'utf8')).cookies[0];
  } catch (e) {
    throw Error(String((e as { stderr?: string }).stderr || (e as Error).message).trim());
  } finally { rmSync(dir, { recursive: true, force: true }); }
}

/** A context signed in to ORIGIN: the pass belongs to that host, and requests to any other host are aborted. */
export async function prodContext(browser: Browser, opts: BrowserContextOptions = {}, origin = ORIGIN): Promise<BrowserContext> {
  const ctx = await browser.newContext(opts);
  const only = new URL(origin).origin;
  const pass = sitePass();
  if (new URL(only).hostname === pass.domain) await ctx.addCookies([pass]);
  await ctx.route(u => new URL(u).origin !== only, r => r.abort());
  return ctx;
}

/** Opens url; when the site sends the page to a sign-in instead, renews the pass and opens it once more. */
export async function openSignedIn(page: Page, url: string, opts?: Parameters<Page['goto']>[1]) {
  const open = async () => {
    try { return { reply: await page.goto(url, opts), away: new URL(page.url()).origin !== new URL(url).origin }; }
    catch (e) { return { error: e, away: /cloudflareaccess\.com/.test(String(e)) }; }
  };
  let was = await open();
  if (was.away) {
    await page.context().addCookies([sitePass(true)]);
    was = await open();
  }
  if ('error' in was) throw was.error;
  if (was.away) throw Error(`${new URL(url).origin} still asks to sign in after a renewed pass`);
  return was.reply;
}
