/// <reference types="node" />
// Run with `npm test`. The licences page's pure helpers.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  countByFamily, countByLicence, ecosystems, filterComponents, licenceFamily, parseLicenses, type ThirdPartyComponent,
} from './licenses.ts';

test('licence families: OR takes the easiest alternative, AND the hardest part', () => {
  assert.equal(licenceFamily('MIT'), 'permissive');
  assert.equal(licenceFamily('MIT OR Apache-2.0'), 'permissive');
  assert.equal(licenceFamily('GPL-2.0 OR Apache-2.0'), 'permissive');
  assert.equal(licenceFamily('MIT OR Apache-2.0 OR LGPL-2.1-or-later'), 'permissive');
  assert.equal(licenceFamily('MPL-2.0'), 'weak copyleft');
  assert.equal(licenceFamily('MPL-2.0 AND MIT'), 'weak copyleft');
  assert.equal(licenceFamily('LGPL-2.1-or-later'), 'weak copyleft');
  assert.equal(licenceFamily('GPL-2.0-only'), 'copyleft');
  assert.equal(licenceFamily('MIT AND BSD-2-Clause AND GPL-2.0-or-later'), 'copyleft');
  assert.equal(licenceFamily('(MIT OR Apache-2.0) AND Unicode-3.0'), 'permissive');
  assert.equal(licenceFamily('LicenseRef-AgentOven-Proprietary'), 'proprietary');
  assert.equal(licenceFamily('unknown'), 'unknown');
  assert.equal(licenceFamily(''), 'unknown');
});

const comps: ThirdPartyComponent[] = [
  { n: 'react', v: '19.2.0', l: 'MIT', e: 'npm', p: ['dashboard'] },
  { n: 'github.com/go-sql-driver/mysql', v: 'v1.11.0', l: 'MPL-2.0', e: 'golang', p: ['agentoven-server'] },
  { n: 'busybox', v: '1.37.0', l: 'GPL-2.0-only', e: 'apk', p: ['ghcr.io/agentoven/agentoven:0.10.0'] },
  { n: 'serde', v: '1.0', l: 'MIT OR Apache-2.0', e: 'cargo', p: ['cli'] },
  { n: 'lodash', v: '4', l: 'MIT', e: 'npm', p: ['dashboard'] },
];

test('counts by licence and by family', () => {
  assert.deepEqual(countByLicence(comps).map((c) => [c.licence, c.count]), [
    ['MIT', 2], ['GPL-2.0-only', 1], ['MIT OR Apache-2.0', 1], ['MPL-2.0', 1],
  ]);
  assert.deepEqual(countByFamily(comps), { permissive: 3, 'weak copyleft': 1, copyleft: 1, proprietary: 0, unknown: 0 });
});

test('filtering by text, kind and family', () => {
  assert.deepEqual(filterComponents(comps, { query: 'REACT' }).map((c) => c.n), ['react']);
  assert.deepEqual(filterComponents(comps, { query: 'mpl' }).map((c) => c.n), ['github.com/go-sql-driver/mysql']);
  assert.deepEqual(filterComponents(comps, { query: 'agentoven:0.10' }).map((c) => c.n), ['busybox']);
  assert.deepEqual(filterComponents(comps, { ecosystem: 'npm' }).map((c) => c.n), ['react', 'lodash']);
  assert.deepEqual(filterComponents(comps, { family: 'copyleft' }).map((c) => c.n), ['busybox']);
  assert.equal(filterComponents(comps, {}).length, comps.length);
});

test('kinds present, most first', () => {
  assert.deepEqual(ecosystems(comps).map((e) => [e.id, e.count, e.label]), [
    ['npm', 2, 'npm package'], ['golang', 1, 'Go module'], ['apk', 1, 'Alpine package'], ['cargo', 1, 'Rust crate'],
  ]);
});

test('a file in the wrong shape is refused with a message', () => {
  assert.throws(() => parseLicenses(null), /missing or not in the expected format/);
  assert.throws(() => parseLicenses({ product: 'x' }), /expected format/);
  const ok = parseLicenses({ product: 'agentoven', version: '1', generated: 't', components: [] });
  assert.deepEqual(ok.notices, []);
});
