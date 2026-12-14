// The open-source components a product ships, read from third-party-licenses.json, which
// scripts/sbom/sbom.py writes next to the SBOM (sbom.cdx.json) when a release is built.

export interface ThirdPartyComponent {
  /** name */ n: string;
  /** version */ v: string;
  /** SPDX licence expression, or "unknown" */ l: string;
  /** where it comes from: golang, npm, cargo, pypi, apk, deb, model, binary */ e: string;
  /** which shipped parts contain it: a binary, the dashboard, an image */ p: string[];
}

export interface ThirdPartyNotice {
  title: string;
  text: string;
}

export interface ThirdPartyLicenses {
  product: string;
  version: string;
  generated: string;
  components: ThirdPartyComponent[];
  notices: ThirdPartyNotice[];
}

export const LICENSES_URL = '/third-party-licenses.json';
export const SBOM_URL = '/sbom.cdx.json';
export const TEXTS_URL = '/THIRD-PARTY-LICENSES.txt';

export const ECOSYSTEM_LABEL: Record<string, string> = {
  golang: 'Go module',
  npm: 'npm package',
  cargo: 'Rust crate',
  pypi: 'Python package',
  apk: 'Alpine package',
  deb: 'Debian/Ubuntu package',
  model: 'Model',
  binary: 'Binary',
};

export type LicenceFamily = 'permissive' | 'weak copyleft' | 'copyleft' | 'proprietary' | 'unknown';

const COPYLEFT = /\b(AGPL|GPL)/i;
const WEAK = /\b(LGPL|MPL|EPL|CDDL)/i;

/**
 * How demanding a licence expression is. With OR, the component may be used under any one alternative, so the
 * least demanding counts ("GPL-2.0 OR Apache-2.0" is permissive); with AND, every part applies.
 */
export function licenceFamily(expr: string): LicenceFamily {
  const e = (expr || '').trim();
  if (!e || e.toLowerCase() === 'unknown') return 'unknown';
  if (/LicenseRef-AgentOven-Proprietary/.test(e)) return 'proprietary';
  const rank: Record<LicenceFamily, number> = { permissive: 0, 'weak copyleft': 1, copyleft: 2, proprietary: 3, unknown: 4 };
  const one = (part: string): LicenceFamily => (WEAK.test(part) ? 'weak copyleft' : COPYLEFT.test(part) ? 'copyleft' : 'permissive');
  const alternatives = e.replace(/[()]/g, ' ').split(/\s+OR\s+/i);
  let best: LicenceFamily = 'unknown';
  for (const alt of alternatives) {
    const worst = alt.split(/\s+AND\s+/i).map(one).reduce((a, b) => (rank[b] > rank[a] ? b : a), 'permissive' as LicenceFamily);
    if (best === 'unknown' || rank[worst] < rank[best]) best = worst;
  }
  return best;
}

export interface LicenceCount {
  licence: string;
  count: number;
  family: LicenceFamily;
}

/** Components per licence, most used first. */
export function countByLicence(components: ThirdPartyComponent[]): LicenceCount[] {
  const m = new Map<string, number>();
  for (const c of components) m.set(c.l, (m.get(c.l) ?? 0) + 1);
  return [...m.entries()]
    .map(([licence, count]) => ({ licence, count, family: licenceFamily(licence) }))
    .sort((a, b) => b.count - a.count || a.licence.localeCompare(b.licence));
}

/** Components per licence family, in a fixed order. */
export function countByFamily(components: ThirdPartyComponent[]): Record<LicenceFamily, number> {
  const out: Record<LicenceFamily, number> = { permissive: 0, 'weak copyleft': 0, copyleft: 0, proprietary: 0, unknown: 0 };
  for (const c of components) out[licenceFamily(c.l)]++;
  return out;
}

export interface ComponentFilter {
  query?: string;
  ecosystem?: string;
  family?: LicenceFamily | '';
}

/** The components that match a search (name, licence or part) and the chosen kind and family. */
export function filterComponents(components: ThirdPartyComponent[], f: ComponentFilter): ThirdPartyComponent[] {
  const q = (f.query ?? '').trim().toLowerCase();
  return components.filter((c) =>
    (!f.ecosystem || c.e === f.ecosystem) &&
    (!f.family || licenceFamily(c.l) === f.family) &&
    (!q || c.n.toLowerCase().includes(q) || c.l.toLowerCase().includes(q) || c.p.some((p) => p.toLowerCase().includes(q))));
}

/** The kinds present, most components first. */
export function ecosystems(components: ThirdPartyComponent[]): { id: string; label: string; count: number }[] {
  const m = new Map<string, number>();
  for (const c of components) m.set(c.e, (m.get(c.e) ?? 0) + 1);
  return [...m.entries()]
    .map(([id, count]) => ({ id, label: ECOSYSTEM_LABEL[id] ?? id, count }))
    .sort((a, b) => b.count - a.count);
}

/** Checks the shape of the file, so a missing or stale file shows a message instead of breaking the page. */
export function parseLicenses(raw: unknown): ThirdPartyLicenses {
  const d = raw as Partial<ThirdPartyLicenses> | null;
  if (!d || !Array.isArray(d.components) || typeof d.product !== 'string') {
    throw new Error('third-party-licenses.json is missing or not in the expected format');
  }
  return { product: d.product, version: d.version ?? '', generated: d.generated ?? '', components: d.components, notices: d.notices ?? [] };
}
