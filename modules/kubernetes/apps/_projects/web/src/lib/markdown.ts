// A small, safe Markdown renderer for ticket descriptions, messages and run
// summaries. Everything is HTML-escaped first; the only markup produced is
// fixed tags, links only to http(s) URLs, and links to tickets in the app.
// Supported: headings, paragraphs, lists (with task boxes), quotes, fenced
// code, inline code, bold, italic, links, bare URLs, pipe tables, rules.

const ESC: Record<string, string> = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' };
export const escapeHTML = (s: string) => s.replace(/[&<>"']/g, (c) => ESC[c]);

const LINKS = String.raw`\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)|(https?:\/\/[^\s<>()]*[^\s<>().,;:!?'"])`;
let LINK = new RegExp(LINKS, 'g');

// setTicketPrefixes turns KEY-123 into links for the projects' own key
// prefixes only (not UTF-8 or SHA-256).
export function setTicketPrefixes(prefixes: string[]) {
  const ps = prefixes.filter((p) => /^[A-Z][A-Z0-9]*$/.test(p));
  LINK = new RegExp(ps.length ? `${LINKS}|\\b((?:${ps.join('|')})-\\d+)\\b` : LINKS, 'g');
}

function inline(raw: string): string {
  // Code spans are literal; everything else gets links, then emphasis.
  return raw
    .split(/(`[^`\n]+`)/)
    .map((part) => {
      if (part.length > 2 && part.startsWith('`') && part.endsWith('`')) return `<code>${escapeHTML(part.slice(1, -1))}</code>`;
      const tokens: string[] = [];
      const hold = (html: string) => `\u0000${tokens.push(html) - 1}\u0000`;
      let s = part.replace(LINK, (_m, text, url, bare, key) => {
        if (url) return hold(`<a href="${escapeHTML(url)}" target="_blank" rel="noopener noreferrer">${escapeHTML(text)}</a>`);
        if (bare) return hold(`<a href="${escapeHTML(bare)}" target="_blank" rel="noopener noreferrer">${escapeHTML(bare)}</a>`);
        return hold(`<a href="/t/${key}" data-internal>${key}</a>`);
      });
      s = escapeHTML(s)
        .replace(/\*\*([^*\n]+)\*\*/g, '<strong>$1</strong>')
        .replace(/__([^_\n]+)__/g, '<strong>$1</strong>')
        .replace(/(^|[^\w*])\*([^*\n]+)\*(?!\w)/g, '$1<em>$2</em>')
        .replace(/(^|[^\w])_([^_\n]+)_(?!\w)/g, '$1<em>$2</em>')
        .replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
      return s.replace(/\u0000(\d+)\u0000/g, (_m, i) => tokens[Number(i)]);
    })
    .join('');
}

const isTableSep = (l: string) => /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/.test(l);
const cells = (l: string) =>
  l
    .trim()
    .replace(/^\||\|$/g, '')
    .split('|')
    .map((c) => c.trim());

export function renderMarkdown(src: string, opts: { breaks?: boolean } = {}): string {
  const lines = (src || '').replace(/\r\n?/g, '\n').split('\n');
  const out: string[] = [];
  let i = 0;
  const para: string[] = [];
  const flush = () => {
    if (para.length) out.push(`<p>${para.map(inline).join(opts.breaks ? '<br>' : ' ')}</p>`);
    para.length = 0;
  };
  while (i < lines.length) {
    const line = lines[i];
    const fence = /^\s*(```|~~~)/.exec(line);
    if (fence) {
      flush();
      const body: string[] = [];
      i++;
      while (i < lines.length && !lines[i].trim().startsWith(fence[1])) body.push(lines[i++]);
      i++;
      out.push(`<pre><code>${escapeHTML(body.join('\n'))}</code></pre>`);
      continue;
    }
    if (!line.trim()) {
      flush();
      i++;
      continue;
    }
    const h = /^(#{1,6})\s+(.*)$/.exec(line);
    if (h) {
      flush();
      const level = Math.min(6, h[1].length + 2);
      out.push(`<h${level}>${inline(h[2])}</h${level}>`);
      i++;
      continue;
    }
    if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(line)) {
      flush();
      out.push('<hr>');
      i++;
      continue;
    }
    if (line.includes('|') && i + 1 < lines.length && isTableSep(lines[i + 1])) {
      flush();
      const head = cells(line);
      i += 2;
      const rows: string[][] = [];
      while (i < lines.length && lines[i].includes('|') && lines[i].trim()) rows.push(cells(lines[i++]));
      out.push(
        `<table><thead><tr>${head.map((c) => `<th>${inline(c)}</th>`).join('')}</tr></thead><tbody>` +
          rows.map((r) => `<tr>${r.map((c) => `<td>${inline(c)}</td>`).join('')}</tr>`).join('') +
          '</tbody></table>',
      );
      continue;
    }
    if (/^\s*>/.test(line)) {
      flush();
      const body: string[] = [];
      while (i < lines.length && /^\s*>/.test(lines[i])) body.push(lines[i++].replace(/^\s*>\s?/, ''));
      out.push(`<blockquote>${renderMarkdown(body.join('\n'), opts)}</blockquote>`);
      continue;
    }
    const li = /^\s*([-*+]|\d+[.)])\s+(.*)$/.exec(line);
    if (li) {
      flush();
      const ordered = /\d/.test(li[1]);
      const items: string[] = [];
      while (i < lines.length) {
        const m = /^\s*([-*+]|\d+[.)])\s+(.*)$/.exec(lines[i]);
        if (m && /\d/.test(m[1]) === ordered) {
          items.push(m[2]);
          i++;
        } else if (items.length && /^\s{2,}\S/.test(lines[i])) {
          items[items.length - 1] += ' ' + lines[i++].trim();
        } else break;
      }
      const tag = ordered ? 'ol' : 'ul';
      out.push(
        `<${tag}>` +
          items
            .map((it) => {
              const task = /^\[([ xX])\]\s+(.*)$/.exec(it);
              if (task) return `<li class="task"><input type="checkbox" disabled${task[1] === ' ' ? '' : ' checked'}> ${inline(task[2])}</li>`;
              return `<li>${inline(it)}</li>`;
            })
            .join('') +
          `</${tag}>`,
      );
      continue;
    }
    para.push(line);
    i++;
  }
  flush();
  return out.join('');
}
