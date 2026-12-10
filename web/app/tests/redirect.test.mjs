// Unit tests for src/utils/redirect.ts. Run with `npm test` (Node's built-in
// test runner; Node >= 22.18 loads the TypeScript module directly).
import { test } from 'node:test';
import assert from 'node:assert/strict';

import {
	isSafeRedirectURL,
	resolveRedirectURL,
	serverValidationURL,
} from '../src/utils/redirect.ts';

const origin = 'https://auth.example.com';
const fallback = `${origin}/app`;

const ctx = (search = '', hash = '', serverRedirectURL = fallback) => ({
	search,
	hash,
	origin,
	serverRedirectURL,
});
const q = (v) => '?redirect_uri=' + encodeURIComponent(v);
const h = (v) => '#redirect_uri=' + encodeURIComponent(v);

const unsafe = [
	'javascript:alert(1)',
	'JavaScript:alert(1)',
	'JAVASCRIPT:alert(1)',
	' javascript:alert(1)',
	'\tjavascript:alert(1)',
	'java\tscript:alert(1)',
	'java\nscript:alert(1)',
	'java\rscript:alert(1)',
	'javascript\u0000:alert(1)',
	'\u00a0javascript:alert(1)',
	'\ufeffjavascript:alert(1)',
	'data:text/html,<script>alert(1)</script>',
	'vbscript:msgbox(1)',
	'blob:https://auth.example.com/uuid',
	'file:///etc/passwd',
	'//evil.example.com/cb',
	'/\\evil.example.com',
	'https:\\\\evil.example.com',
	'https:/evil.example.com',
	'https:evil.example.com',
	'https:///evil.example.com',
	'https://',
	'https://auth.example.com /app',
	'https://evil.example.com\\@auth.example.com/cb',
	'https://ev\til.example.com/cb',
	'https://auth.example.com\t/cb',
	'https://auth.example.com\u00a0.evil.example.com/cb',
	'/app',
	'app',
	'',
];

test('isSafeRedirectURL accepts only absolute http(s) URLs', () => {
	for (const v of unsafe) {
		assert.equal(isSafeRedirectURL(v), false, JSON.stringify(v));
	}
	assert.equal(isSafeRedirectURL(undefined), false);
	assert.equal(isSafeRedirectURL(null), false);
	assert.equal(isSafeRedirectURL(42), false);
	for (const v of [
		'https://auth.example.com/app',
		'http://localhost:3000/callback?x=1#frag',
		'HTTPS://APP.EXAMPLE.COM/cb',
		'https://app.example.com:8443/cb',
	]) {
		assert.equal(isSafeRedirectURL(v), true, v);
	}
});

test('unsafe values fall back to /app from every source and never reload', () => {
	for (const v of unsafe.filter(Boolean)) {
		for (const c of [
			ctx(q(v), '', v), // even if a server value somehow matched
			ctx('', h(v)),
			ctx('?redirectURL=' + encodeURIComponent(v)),
			ctx('', '#redirectURL=' + encodeURIComponent(v)),
		]) {
			assert.equal(resolveRedirectURL(c), fallback, JSON.stringify(v));
			assert.equal(serverValidationURL(c, '/app'), null, JSON.stringify(v));
		}
	}
});

test('the server-validated value is used', () => {
	const cb = 'https://client.example.com/callback';
	const c = ctx(q(cb), '', cb);
	assert.equal(resolveRedirectURL(c), cb);
	assert.equal(serverValidationURL(c, '/app'), null);
});

test('same-origin values are used without the server value', () => {
	const own = `${origin}/app/settings`;
	assert.equal(resolveRedirectURL(ctx('', h(own))), own);
	assert.equal(
		resolveRedirectURL(ctx('?redirectURL=' + encodeURIComponent(own))),
		own,
	);
	assert.equal(serverValidationURL(ctx('', h(own)), '/app'), null);
});

test('an external value the server has not validated is not used', () => {
	const evil = 'https://evil.example.com/cb';
	assert.equal(resolveRedirectURL(ctx('', h(evil))), fallback);
	assert.equal(
		resolveRedirectURL(ctx('?redirectURL=' + encodeURIComponent(evil))),
		fallback,
	);
	// A look-alike origin is not same-origin.
	assert.equal(
		resolveRedirectURL(ctx('', h('https://auth.example.com.evil.example/cb'))),
		fallback,
	);
	assert.equal(
		resolveRedirectURL(ctx('', h('http://auth.example.com/app'))),
		fallback,
	);
});

test('an external fragment value is sent to the server for validation', () => {
	const cb = 'https://client.example.com/callback';
	const url = serverValidationURL(
		ctx(
			'',
			// The shape /authorize sends with response_mode=fragment, including
			// its pending-request key `code`.
			'#client_id=abc&state=s1&response_mode=fragment&code=k1&redirect_uri=' +
				encodeURIComponent(cb),
		),
		'/app/signup',
	);
	assert.ok(url && url.startsWith('/app/signup?'), url);
	const p = new URLSearchParams(url.substring('/app/signup?'.length));
	assert.equal(p.get('redirect_uri'), cb);
	assert.equal(p.get('code'), 'k1');
	assert.equal(p.get('client_id'), 'abc');
	assert.equal(p.get('state'), 's1');
	assert.equal(p.get('response_mode'), 'fragment');
});

test('the redirectURL alias is sent to the server as redirect_uri', () => {
	const cb = 'https://client.example.com/callback';
	const url = serverValidationURL(
		ctx('?state=s1&redirectURL=' + encodeURIComponent(cb)),
		'/app',
	);
	const p = new URLSearchParams(url.substring('/app?'.length));
	assert.equal(p.get('redirect_uri'), cb);
	assert.equal(p.has('redirectURL'), false);
	assert.equal(p.get('state'), 's1');
});

test('query params win over fragment params, as in the login UI', () => {
	const cb = 'https://client.example.com/callback';
	const url = serverValidationURL(
		ctx(
			'?state=fromquery',
			'#state=fromfragment' + '&redirect_uri=' + encodeURIComponent(cb),
		),
		'/app',
	);
	const p = new URLSearchParams(url.substring('/app?'.length));
	assert.equal(p.get('state'), 'fromquery');
});

test('credentials are never moved into the query string', () => {
	const cb = 'https://client.example.com/callback';
	for (const k of [
		'access_token',
		'id_token',
		'refresh_token',
		'token',
		'otp',
	]) {
		const c = ctx('', `#${k}=secret&redirect_uri=` + encodeURIComponent(cb));
		assert.equal(serverValidationURL(c, '/app'), null, k);
		assert.equal(resolveRedirectURL(c), fallback, k);
	}
});

test('a query redirect_uri is never reloaded (the server already checked it)', () => {
	const c = ctx(
		q('https://client.example.com/callback'),
		'',
		'https://client.example.com/callback',
	);
	assert.equal(serverValidationURL(c, '/app'), null);
});

test('no redirect requested uses the default', () => {
	assert.equal(resolveRedirectURL(ctx()), fallback);
	assert.equal(serverValidationURL(ctx(), '/app'), null);
});

// The server accepts a redirect_uri whose path or query holds a space or a
// backslash (2.5.2 followed it). Those characters only disguise a target in the
// scheme or host, which stay strictly checked.
test('whitespace and backslashes after the host are accepted', () => {
	for (const v of [
		'http://localhost:3000/cb?a=b c',
		'https://app.example.com/cb?next=a\\b',
		'https://app.example.com/a b/cb',
		'https://app.example.com/cb#x y',
	]) {
		assert.equal(isSafeRedirectURL(v), true, JSON.stringify(v));
		assert.equal(resolveRedirectURL(ctx(q(v), '', v)), v, JSON.stringify(v));
	}
});
