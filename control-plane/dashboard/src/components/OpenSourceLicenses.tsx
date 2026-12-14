import { useEffect, useMemo, useState } from 'react';
import { Download, FileText, Search } from 'lucide-react';
import { Card, Spinner, ErrorBanner } from './UI';
import {
  LICENSES_URL, SBOM_URL, TEXTS_URL, ECOSYSTEM_LABEL, countByFamily, countByLicence, ecosystems, filterComponents,
  licenceFamily, parseLicenses, type LicenceFamily, type ThirdPartyLicenses,
} from '../lib/licenses';

const FAMILY_TONE: Record<LicenceFamily, string> = {
  permissive: 'text-emerald-500',
  'weak copyleft': 'text-amber-500',
  copyleft: 'text-orange-500',
  proprietary: 'text-[var(--ao-text-muted)]',
  unknown: 'text-red-500',
};

const FAMILY_HELP: Record<LicenceFamily, string> = {
  permissive: 'MIT, Apache-2.0, BSD, ISC and similar: keep the notices',
  'weak copyleft': 'MPL, LGPL: shipped unmodified, with the licence text',
  copyleft: 'GPL: operating-system packages inside the images, shipped unmodified; their source is named in the licence texts',
  proprietary: 'AgentOven code built in',
  unknown: 'Licence not found in the package: listed for review',
};

const PAGE = 200;

const field =
  'px-2.5 py-1.5 rounded-lg text-sm bg-[var(--ao-bg)] border border-[var(--ao-border)] text-[var(--ao-text)] ' +
  'outline-none focus:border-[var(--ao-brand)]';

/**
 * The open-source components this product ships, with their licences, the notices their licences ask us to
 * pass on, and links to the SBOM (CycloneDX) and the full licence texts.
 */
export default function OpenSourceLicenses() {
  const [data, setData] = useState<ThirdPartyLicenses | null>(null);
  const [error, setError] = useState('');
  const [query, setQuery] = useState('');
  const [ecosystem, setEcosystem] = useState('');
  const [family, setFamily] = useState<LicenceFamily | ''>('');
  const [shown, setShown] = useState(PAGE);

  useEffect(() => {
    fetch(LICENSES_URL)
      .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`${LICENSES_URL}: HTTP ${r.status}`))))
      .then((j) => setData(parseLicenses(j)))
      .catch((e: Error) => setError(e.message));
  }, []);

  const rows = useMemo(() => (data ? filterComponents(data.components, { query, ecosystem, family }) : []), [data, query, ecosystem, family]);
  const families = useMemo(() => (data ? countByFamily(data.components) : null), [data]);
  const kinds = useMemo(() => (data ? ecosystems(data.components) : []), [data]);
  const top = useMemo(() => (data ? countByLicence(data.components).slice(0, 8) : []), [data]);

  if (error) return <ErrorBanner message={`The list of open-source components could not be loaded. ${error}`} />;
  if (!data || !families) return <Spinner />;

  return (
    <div className="space-y-4">
      <Card>
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0">
            <p className="text-sm">
              <strong>{data.product} {data.version}</strong> ships <strong>{data.components.length}</strong> open-source
              components. Each is listed with its licence; the licence and notice texts they require are in the full text.
            </p>
            <p className="text-xs text-[var(--ao-text-muted)] mt-1">
              Generated {data.generated ? new Date(data.generated).toLocaleString() : 'with this build'} from what the
              release contains: compiled-in modules, the dashboard&apos;s packages, and the packages inside its container images.
            </p>
          </div>
          <div className="flex flex-wrap gap-2">
            <a href={SBOM_URL} download className="inline-flex items-center gap-1.5 text-xs px-3 py-1.5 rounded-lg border border-[var(--ao-border)] hover:border-[var(--ao-brand)]">
              <Download size={14} /> SBOM (CycloneDX)
            </a>
            <a href={TEXTS_URL} target="_blank" rel="noreferrer" className="inline-flex items-center gap-1.5 text-xs px-3 py-1.5 rounded-lg border border-[var(--ao-border)] hover:border-[var(--ao-brand)]">
              <FileText size={14} /> Full licence texts
            </a>
          </div>
        </div>
        <div className="grid grid-cols-2 md:grid-cols-5 gap-3 mt-4">
          {(Object.keys(families) as LicenceFamily[]).filter((f) => families[f] > 0 || f === 'unknown').map((f) => (
            <button key={f} type="button" onClick={() => { setFamily(family === f ? '' : f); setShown(PAGE); }}
              title={FAMILY_HELP[f]}
              className={`text-left p-3 rounded-lg border transition-colors ${family === f ? 'border-[var(--ao-brand)]' : 'border-[var(--ao-border)] hover:border-[var(--ao-text-muted)]'}`}>
              <div className={`text-lg font-semibold ${FAMILY_TONE[f]}`}>{families[f]}</div>
              <div className="text-xs text-[var(--ao-text-muted)] capitalize">{f}</div>
            </button>
          ))}
        </div>
        <div className="flex flex-wrap gap-1.5 mt-3">
          {top.map((t) => (
            <button key={t.licence} type="button" onClick={() => { setQuery(t.licence); setShown(PAGE); }}
              className="text-xs font-mono px-2 py-0.5 rounded border border-[var(--ao-border)] hover:border-[var(--ao-brand)]">
              {t.licence} · {t.count}
            </button>
          ))}
        </div>
      </Card>

      <Card>
        <div className="flex flex-wrap items-center gap-2 mb-3">
          <label className="relative flex-1 min-w-48">
            <Search size={14} className="absolute left-2.5 top-2.5 text-[var(--ao-text-muted)]" />
            <input aria-label="Search components" className={`${field} w-full pl-8`} placeholder="Search name, licence or part"
              value={query} onChange={(e) => { setQuery(e.target.value); setShown(PAGE); }} />
          </label>
          <select aria-label="Kind" className={field} value={ecosystem} onChange={(e) => { setEcosystem(e.target.value); setShown(PAGE); }}>
            <option value="">All kinds</option>
            {kinds.map((k) => <option key={k.id} value={k.id}>{k.label} ({k.count})</option>)}
          </select>
          <span className="text-xs text-[var(--ao-text-muted)]">{rows.length} shown</span>
        </div>
        <div className="overflow-x-auto">
          <table className="w-full text-sm">
            <thead>
              <tr className="text-left text-xs text-[var(--ao-text-muted)] border-b border-[var(--ao-border)]">
                <th className="py-2 pr-3 font-medium">Component</th>
                <th className="py-2 pr-3 font-medium">Version</th>
                <th className="py-2 pr-3 font-medium">Licence</th>
                <th className="py-2 pr-3 font-medium">Kind</th>
                <th className="py-2 font-medium">Shipped in</th>
              </tr>
            </thead>
            <tbody>
              {rows.slice(0, shown).map((c) => (
                <tr key={`${c.e}:${c.n}@${c.v}`} className="border-b border-[var(--ao-border)] last:border-0 align-top">
                  <td className="py-1.5 pr-3 font-mono text-xs break-all">{c.n}</td>
                  <td className="py-1.5 pr-3 font-mono text-xs text-[var(--ao-text-muted)] break-all">{c.v}</td>
                  <td className={`py-1.5 pr-3 font-mono text-xs ${FAMILY_TONE[licenceFamily(c.l)]}`}>{c.l}</td>
                  <td className="py-1.5 pr-3 text-xs whitespace-nowrap">{ECOSYSTEM_LABEL[c.e] ?? c.e}</td>
                  <td className="py-1.5 text-xs text-[var(--ao-text-muted)] break-all">{c.p.join(', ')}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {rows.length > shown && (
          <button type="button" onClick={() => setShown(shown + PAGE)} className="mt-3 text-xs text-[var(--ao-brand)] hover:underline">
            Show {Math.min(PAGE, rows.length - shown)} more of {rows.length - shown}
          </button>
        )}
      </Card>

      {data.notices.length > 0 && (
        <Card>
          <h2 className="text-sm font-semibold mb-2">Notices</h2>
          <p className="text-xs text-[var(--ao-text-muted)] mb-3">Attribution notices the components ask to be passed on.</p>
          <div className="space-y-2">
            {data.notices.map((n) => (
              <details key={n.title} className="rounded-lg border border-[var(--ao-border)] px-3 py-2">
                <summary className="text-xs font-mono cursor-pointer">{n.title}</summary>
                <pre className="mt-2 text-xs whitespace-pre-wrap text-[var(--ao-text-muted)]">{n.text}</pre>
              </details>
            ))}
          </div>
        </Card>
      )}
    </div>
  );
}
