// Redirect URL handling for the login UI.
//
// The redirect URL ends up in client-side navigations (the authorizer-react
// SDK calls window.location.replace / .href with it), so a value such as
// `javascript:...` would run script on this origin. The server validates the
// `redirect_uri` query parameter before it renders /app and injects the
// result as window.__authorizer__.redirectURL; it cannot see the URL fragment
// or the `redirectURL` alias. The rules here:
//
//   1. Only an absolute http: or https: URL is ever used.
//   2. It must be the value the server validated, or on this page's origin.
//   3. Anything else falls back to `${origin}/app`.
//
// A safe external value the server has not seen yet (from the fragment, as
// /authorize sends with response_mode=fragment, or from the alias) is handed to
// the server for validation by reloading the page with it as ?redirect_uri
// (see serverValidationURL), so allow-listed flows keep working.
//
// This module has no imports so the Node test runner can load it directly.

// Whitespace (ASCII and Unicode), control characters and backslashes.
// eslint-disable-next-line no-control-regex
const UNSAFE_CHARS =
	/[\u0000-\u0020\u007f-\u00a0\u1680\u2000-\u200f\u2028-\u202f\u205f\u3000\ufeff\\]/;

// Parameters that must never be moved from the fragment into the query
// string, where servers and proxies log them. `code` is not listed: the
// /authorize hand-off to this page carries its pending-request key under that
// name, and /authorize itself puts it in the query in query mode.
const SENSITIVE_PARAMS = [
	'access_token',
	'id_token',
	'refresh_token',
	'token',
	'otp',
];

/**
 * isSafeRedirectURL reports whether raw is an absolute http(s) URL whose scheme
 * and host hold no whitespace, control characters or backslashes, which URL
 * parsers strip or reinterpret (`java\tscript:`, ` javascript:`,
 * `https:\\evil`, `https://evil\\@good`). After the host they are harmless:
 * the target is already fixed, and the server accepts them there.
 */
export function isSafeRedirectURL(raw: unknown): raw is string {
	if (typeof raw !== 'string' || raw === '') return false;
	const authority = /^https?:\/\/([^/?#]*)/i.exec(raw);
	if (!authority || authority[1] === '' || UNSAFE_CHARS.test(authority[1])) {
		return false;
	}
	let parsed: URL;
	try {
		parsed = new URL(raw);
	} catch {
		return false;
	}
	return (
		(parsed.protocol === 'http:' || parsed.protocol === 'https:') &&
		parsed.hostname !== ''
	);
}

export interface RedirectContext {
	/** window.location.search */
	search: string;
	/** window.location.hash */
	hash: string;
	/** window.location.origin */
	origin: string;
	/** window.__authorizer__.redirectURL: the server-validated value. */
	serverRedirectURL?: unknown;
}

function params(ctx: RedirectContext) {
	const query = new URLSearchParams(ctx.search);
	const fragment = new URLSearchParams(
		ctx.hash.startsWith('#') ? ctx.hash.substring(1) : ctx.hash,
	);
	return { query, fragment };
}

/** The redirect value the URL asks for, with the login UI's precedence. */
function requestedRedirect(ctx: RedirectContext): string {
	const { query, fragment } = params(ctx);
	return (
		query.get('redirect_uri') ||
		fragment.get('redirect_uri') ||
		query.get('redirectURL') ||
		fragment.get('redirectURL') ||
		''
	);
}

function isAccepted(raw: string, ctx: RedirectContext): boolean {
	if (!isSafeRedirectURL(raw)) return false;
	if (raw === ctx.serverRedirectURL) return true;
	return new URL(raw).origin === ctx.origin;
}

/** currentRedirectContext reads the RedirectContext of the current page. */
export function currentRedirectContext(): RedirectContext {
	const w = globalThis as unknown as {
		location: Location;
		__authorizer__?: { redirectURL?: unknown };
	};
	return {
		search: w.location.search,
		hash: w.location.hash,
		origin: w.location.origin,
		serverRedirectURL: w.__authorizer__?.redirectURL,
	};
}

/**
 * resolveRedirectURL returns the redirect URL the login UI may hand to the
 * SDK: the requested one when accepted, else `${origin}/app`.
 */
export function resolveRedirectURL(ctx: RedirectContext): string {
	const fallback = `${ctx.origin}/app`;
	const raw = requestedRedirect(ctx);
	return raw && isAccepted(raw, ctx) ? raw : fallback;
}

/**
 * serverValidationURL returns the same-origin URL (path + query) to reload so
 * the server validates a requested redirect it has not seen, or null when no
 * reload is needed: nothing requested, already accepted, unsafe (never sent
 * anywhere), or the fragment carries credentials that must stay out of the
 * query string. pathname is window.location.pathname.
 */
export function serverValidationURL(
	ctx: RedirectContext,
	pathname: string,
): string | null {
	const { query, fragment } = params(ctx);
	if (query.get('redirect_uri')) return null; // the server validated it
	const raw = requestedRedirect(ctx);
	if (!raw || !isSafeRedirectURL(raw) || isAccepted(raw, ctx)) return null;
	if (SENSITIVE_PARAMS.some((k) => fragment.has(k) || query.has(k))) {
		return null;
	}
	// Same precedence as the login UI: query over fragment.
	const merged = new URLSearchParams(fragment);
	for (const [k, v] of query.entries()) merged.set(k, v);
	merged.delete('redirectURL');
	merged.set('redirect_uri', raw);
	return `${pathname}?${merged.toString()}`;
}

// Parameters that mark a page load as an OAuth /authorize request. Such a
// request is resumed through /authorize after sign-in (see Root.tsx), never by
// navigating to its redirect_uri directly.
const AUTHORIZE_PARAMS = ['response_type', 'response_mode', 'client_id'];

/**
 * mfaReturnURL returns where to send the browser once the MFA step the server
 * redirected this page to (mfa_required=1) completes, or null to stay on the
 * login UI.
 *
 * An org SSO login held for MFA lands here with the app's redirect_uri and
 * state instead of on the app itself. Once MFA completes, the browser goes to
 * that redirect_uri with the state appended, exactly where the uninterrupted
 * SSO login would have landed. Only a redirect_uri the server validated for
 * this page (or on this origin) is used, and an /authorize request is left to
 * the /authorize resumption.
 */
export function mfaReturnURL(ctx: RedirectContext): string | null {
	const { query } = params(ctx);
	if (query.get('mfa_required') !== '1') return null;
	if (AUTHORIZE_PARAMS.some((k) => (query.get(k) || '') !== '')) return null;
	const raw = query.get('redirect_uri') || '';
	if (!raw || !isAccepted(raw, ctx)) return null;
	const sep = raw.includes('?') ? '&' : '?';
	return `${raw}${sep}state=${encodeURIComponent(query.get('state') || '')}`;
}
