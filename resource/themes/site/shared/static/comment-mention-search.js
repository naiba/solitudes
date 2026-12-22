// The draft may still be incomplete. Track opening delimiters up to the caret
// rather than requiring a closing fence, backtick or link destination.
function inMarkdownLiteral(before) {
    let fence = '', ticks = 0, destination = 0, content;
    const lines = before.split('\n');
    for (const [index, line] of lines.entries()) {
        content = line.replace(/^(?: {0,3}>[ \t]?)+/, '');
        const marker = /^ {0,3}(`{3,}|~{3,})/.exec(content)?.[1];
        if (fence) {
            if (marker?.startsWith(fence) && content.trim() === marker) fence = '';
            continue;
        }
        if (marker) {
            fence = marker;
            ticks = destination = 0;
            continue;
        }
        if (index < lines.length - 1 && !content.trim()) ticks = destination = 0;
        for (const [token] of content.matchAll(/\\.|`+|\]\(|[()]/g)) {
            if (destination) {
                if (token.endsWith('(') && token[0] !== '\\') destination++;
                if (token === ')') destination--;
            } else if (token[0] === '`') {
                if (!ticks) ticks = token.length;
                else if (ticks === token.length) ticks = 0;
            } else if (!ticks && token === '](') destination = 1;
        }
    }
    return fence || ticks || destination || /^(?: {4}|\t| {0,3}\[[^\]]+\]:)/.test(content);
}

// Textarea selections use UTF-16 offsets. The suffix belongs to the draft,
// including when the reader inserts a mention directly before Chinese text.
export function mentionAt(draft, caret, end = caret) {
    if (caret !== end || caret <= 0 || caret > draft.length) return null;
    const prefix = draft.slice(0, caret);
    const match = /@(?:[\p{L}\p{N}\p{M}_][\p{L}\p{N}\p{M}_.-]*(?:@[a-z0-9.-]*(?::\d{0,5})?)?)?$/iu.exec(prefix);
    // Do not send or truncate an overlong address (name, DNS host and port).
    if (!match || Array.from(match[0]).length > 1 + 64 + 1 + 253 + 1 + 5) return null;
    const before = prefix.slice(0, match.index);
    if (before && !/[\s\p{Script=Han}([{<"'“‘（【「『，。！？：、；,;!?:]$/u.test(before)) return null;
    if (/(?:\b\w+:\/\/|www\.)\S*$/i.test(before) || inMarkdownLiteral(before)) return null;
    return {start: match.index, end: caret, query: match[0].slice(1)};
}

export function mentionEdit(draft, {start, end}, handle) {
    return {start, end: draft[end] === ' ' ? end + 1 : end, text: handle + ' '};
}

// As for article mentions, discovery needs a whole host, not just a prefix.
function remoteAddress(query) {
    const match = /^[a-z0-9_][a-z0-9_.-]{0,63}@([a-z0-9.-]+)(?::(\d{1,5}))?$/i.exec(query);
    if (!match || match[1].length > 253 || (match[2] && (+match[2] < 1 || +match[2] > 65535))) return false;
    const labels = match[1].split('.');
    return labels.length > 1 && labels.every(label => label && label.length <= 63 && !label.startsWith('-') && !label.endsWith('-'));
}

// Mirror the search endpoint while waiting for it. In particular, matching
// a domain must not accidentally select a local account by its nickname.
function matchRank(handle, name, term) {
    if (!term) return 0;
    const [user, host] = handle.slice(1).split('@');
    const [prefix, domain] = term.split('@');
    if (domain !== undefined) {
        if (handle === '@' + term) return 0;
        return user.startsWith(prefix) && host?.startsWith(domain) ? 3 : -1;
    }
    if (user === term) return host ? 1 : 0;
    if (name === term) return 2;
    if (user.startsWith(term)) return 3;
    if (name.startsWith(term)) return 4;
    if (name.includes(term)) return 5;
    return host?.startsWith(term) ? 6 : -1;
}

function candidatesFor(candidates, query, remote) {
    const seen = new Set();
    const matches = [];
    const term = query.toLowerCase();
    for (const candidate of candidates) {
        const handle = candidate.handle.toLowerCase();
        if (seen.has(handle) || (!remote && handle.includes('@', 1))) continue;
        const rank = matchRank(handle, (candidate.name || '').toLowerCase(), term);
        if (rank < 0) continue;
        seen.add(handle);
        matches.push({candidate, rank});
    }
    return matches.sort((a, b) => a.rank - b.rank).slice(0, 8).map(match => match.candidate);
}

export function mentionSearch(slug, show, publication = false) {
    // A reply can change who is eligible. Only reuse this editor's authorized
    // results, never the authors, names or handles found in the page markup.
    let target, recommendations = [], recent = [];
    let timer, request, resolvable;

    function cancel() {
        clearTimeout(timer);
        request?.abort();
        resolvable = null;
    }

    async function lookup(query, resolve) {
        request = new AbortController();
        const {signal} = request;
        const url = publication ? '/account/api/mentions' : '/api/comment/mentions';
        const terms = publication ? {q: query} : {slug, q: query, reply_to: target};
        try {
            const response = resolve ? await fetch(url + '/resolve', {
                method: 'POST', headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({slug, handle: '@' + query}), signal,
            }) : await fetch(url + '?' + new URLSearchParams(terms), {signal, cache: 'no-store'});
            if (!response.ok) throw new Error();
            const {candidates, remote} = await response.json();
            if (signal.aborted) return;
            recent = candidatesFor(candidates ?? [], '', remote);
            if (!query) recommendations = recent;
            else if (!remote) recommendations = candidatesFor(recommendations, '', false);
            const disabled = !remote && query.includes('@');
            if (!publication && remote && !resolve && remoteAddress(query) && !recent.some(person => person.handle.toLowerCase() === '@' + query.toLowerCase())) {
                resolvable = query;
            }
            show(recent, disabled ? 'disabled' : recent.length || resolvable ? '' : 'empty', !!resolvable);
        } catch {
            if (signal.aborted) return;
            recommendations = recent = [];
            show([], 'failed', false);
        }
    }

    function search(query, replyTo) {
        cancel();
        if (target !== replyTo) {
            target = replyTo;
            recommendations = recent = [];
        }
        const relevant = query ? recent : recent.filter(person => person.role === 'author' || person.role === 'participant');
        show(candidatesFor([...recommendations, ...relevant], query, true), '', false);
        timer = setTimeout(() => lookup(query, false), 150);
    }

    function resolve() {
        if (!resolvable) return;
        const query = resolvable;
        cancel();
        show([], 'resolving', false);
        return lookup(query, true);
    }

    return {search, resolve, cancel};
}
