// Requirement: T-FLT-845 — profile timezone must not be saved automatically on page load for shared/agent persons
// or for human people without explicit consent or an explicit setting; explicit setTimezone writes person_settings_set.
// Risk: opening Fleet as a shared/agent identity (e.g. site-agents) or from another device silently overwrites the
// profile timezone used by agents and Telegram notifications.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { registerAccessValidator, registerAccessBaseline, ensureAccessGeneration } from '../../app/src/access.ts';

let activeIdentity = { identityKey: 'site-agents', grantsVersion: 'one' };
registerAccessValidator(async () => activeIdentity);
registerAccessBaseline(async () => ({ cursor: 0, activate() {}, dispose() {} }));
await ensureAccessGeneration();

import { prefs, primePrefs, loadPrefs, setTimezone, prefsSaved } from '../../app/src/prefs.ts';
import { clearAll } from '../../app/src/offline.ts';

const baseSettings = (email: string, timezone: string) => ({
  email,
  order: 'list' as const,
  pins: [],
  views: [],
  focus: [],
  focusPresets: [],
  ignored: [],
  widths: {},
  rowPins: {},
  navCollapsed: false,
  railPinned: false,
  lastViews: {},
  listGroups: {},
  navCounters: {},
  panels: {},
  timezone,
});

test('main.tsx has no automatic browser timezone write on page load', () => {
  const src = readFileSync(resolve(import.meta.dirname, '../../app/src/main.tsx'), 'utf8');
  assert.doesNotMatch(src, /resolvedOptions\(\)\.timeZone/, 'main.tsx must not read browser timezone for automatic saving');
  assert.doesNotMatch(src, /savePrefs\([^)]*timezone/, 'main.tsx must not auto-save timezone via savePrefs');
});

test('shared/agent person: loading preferences never writes timezone automatically', async () => {
  const savedFetch = globalThis.fetch;
  const writes: unknown[] = [];
  (globalThis as any).fetch = async (url: string, init?: { body?: string }) => {
    const opName = String(url).split('/api/ops/')[1];
    const body = init?.body ? JSON.parse(init.body) : {};
    if (opName === 'person_settings_set') writes.push(body);
    return new Response(JSON.stringify(baseSettings('site-agents', '')), {
      status: 200,
      headers: { 'content-type': 'application/json' },
    });
  };
  try {
    activeIdentity = { identityKey: 'site-agents', grantsVersion: 'one' };
    await clearAll();
    primePrefs(baseSettings('site-agents', ''));
    await loadPrefs();
    await prefsSaved();
    assert.equal(writes.length, 0, 'shared/agent person must not trigger person_settings_set on load');
    assert.equal(prefs.value.timezone, '');
  } finally {
    globalThis.fetch = savedFetch;
  }
});

test('human person: loading preferences never writes timezone automatically, while explicit setTimezone saves it', async () => {
  const savedFetch = globalThis.fetch;
  const writes: Array<Record<string, unknown>> = [];
  let storedZone = 'UTC';
  (globalThis as any).fetch = async (url: string, init?: { body?: string }) => {
    const opName = String(url).split('/api/ops/')[1];
    const body = init?.body ? JSON.parse(init.body) : {};
    if (opName === 'person_settings_set') {
      writes.push(body);
      if (typeof body.timezone === 'string') storedZone = body.timezone;
    }
    return new Response(JSON.stringify(baseSettings('alex@example.test', storedZone)), {
      status: 200,
      headers: { 'content-type': 'application/json' },
    });
  };
  try {
    activeIdentity = { identityKey: 'alex@example.test', grantsVersion: 'one' };
    await clearAll();
    primePrefs(baseSettings('alex@example.test', 'UTC'));
    await loadPrefs();
    await prefsSaved();
    assert.equal(writes.length, 0, 'human person must not trigger person_settings_set on load without explicit setting');
    assert.equal(prefs.value.timezone, 'UTC');

    setTimezone('Asia/Bangkok');
    await prefsSaved();
    assert.deepEqual(writes, [{ timezone: 'Asia/Bangkok', timezoneExplicit: true }]);
    assert.equal(prefs.value.timezone, 'Asia/Bangkok');

    setTimezone('');
    await prefsSaved();
    assert.deepEqual(writes, [
      { timezone: 'Asia/Bangkok', timezoneExplicit: true },
      { timezone: '' },
    ]);
    assert.equal(prefs.value.timezone, '');
  } finally {
    globalThis.fetch = savedFetch;
  }
});
