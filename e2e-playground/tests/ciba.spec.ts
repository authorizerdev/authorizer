// e2e-playground/tests/ciba.spec.ts
//
// CIBA approval through the real login UI. The approval link in the email is
// opened with no session: the server sends the browser to /app with the link
// as redirect_uri, the login UI must hand the user back to /oauth/bc-approve
// after sign-in (isCibaApproveURL in web/app/src/Root.tsx) rather than to its
// own dashboard, and approving there lets the agent's poll redeem tokens. A
// second request, opened with that session still live, goes straight to the
// approval page, and a deny reaches the agent as access_denied.
//
// Runs in the `ciba` project (authorizer-ciba: --enable-ciba, behind TLS).
import { test, expect, APIRequestContext } from '@playwright/test';
import crypto from 'node:crypto';
import { graphql } from '../fixtures/graphqlRequest';
import { waitForEmailLink } from '../fixtures/mailpit';

const PASSWORD = 'Str0ngPassw0rd!';
const RESOURCE = 'https://api.example.com/payments';
const APPROVAL_LINK = /(https:\/\/\S+\/oauth\/bc-approve\?id=\S+)/;
const ADMIN_SECRET = process.env.AUTHORIZER_ADMIN_SECRET || 'e2e-admin-secret';

async function createAgent(request: APIRequestContext, baseURL: string) {
  const res = await request.post(`${baseURL}/graphql`, {
    data: {
      query: `mutation ($params: CreateClientRequest!) {
        _create_client(params: $params) { client { client_id } client_secret }
      }`,
      variables: {
        params: {
          name: `E2E payments agent ${crypto.randomUUID().slice(0, 8)}`,
          allowed_scopes: ['openid', 'payments:write'],
          backchannel_token_delivery_mode: 'poll',
        },
      },
    },
    headers: { Origin: baseURL, 'x-authorizer-admin-secret': ADMIN_SECRET },
  });
  const body = await res.json();
  expect(body.errors, JSON.stringify(body.errors)).toBeUndefined();
  const { client, client_secret } = body.data._create_client;
  return {
    clientId: client.client_id as string,
    auth: 'Basic ' + Buffer.from(`${client.client_id}:${client_secret}`).toString('base64'),
  };
}

function decodeJWT(jwt: string): Record<string, any> {
  return JSON.parse(Buffer.from(jwt.split('.')[1], 'base64url').toString());
}

test('approval link signs the user in, returns to the approval page, and the agent gets tokens', async ({
  page,
  request,
  baseURL,
}) => {
  const email = `ciba-${crypto.randomUUID()}@example.com`;
  const signup = await graphql(
    request,
    baseURL!,
    `mutation ($params: SignUpRequest!) { signup(params: $params) { user { id } } }`,
    { params: { email, password: PASSWORD, confirm_password: PASSWORD } }
  );
  const userId: string = signup.signup.user.id;
  const agent = await createAgent(request, baseURL!);

  const ask = async (bindingMessage: string) => {
    const res = await request.post(`${baseURL}/oauth/bc-authorize`, {
      headers: { Authorization: agent.auth },
      form: { scope: 'openid payments:write', login_hint: userId, binding_message: bindingMessage, resource: RESOURCE },
    });
    expect(res.status()).toBe(200);
    return (await res.json()).auth_req_id as string;
  };
  const poll = async (authReqId: string) => {
    const res = await request.post(`${baseURL}/oauth/token`, {
      headers: { Authorization: agent.auth },
      form: { grant_type: 'urn:openid:params:grant-type:ciba', auth_req_id: authReqId },
    });
    return { status: res.status(), body: await res.json() };
  };

  // 1. No session: the link detours through the login UI and comes back.
  const first = await ask('Pay $40 to Acme Corp');
  expect((await poll(first)).body.error).toBe('authorization_pending');
  const link = await waitForEmailLink(request, email, APPROVAL_LINK);
  await page.goto(link);
  await page.waitForURL((u) => /^\/app\/?$/.test(u.pathname));
  await page.fill('#authorizer-login-email-or-phone-number', email);
  await page.fill('#authorizer-login-password', PASSWORD);
  await page.getByRole('button', { name: 'Log In' }).click();
  await page.waitForURL((u) => u.pathname === '/oauth/bc-approve');
  await expect(page.locator('h2')).toContainText('is asking for your approval');
  await expect(page.getByText('Pay $40 to Acme Corp')).toBeVisible();
  await page.locator('button[value="approve"]').click();
  await expect(page.locator('h2')).toHaveText('Approved');

  const approved = await poll(first);
  expect(approved.status, JSON.stringify(approved.body)).toBe(200);
  const claims = decodeJWT(approved.body.access_token);
  expect(claims.sub).toBe(userId);
  expect(claims.act).toEqual({ sub: agent.clientId });
  expect(claims.aud).toContain(RESOURCE);
  expect((await poll(first)).body.error).toBe('invalid_grant'); // single redemption

  // 2. Session still live: the next link opens the approval page directly.
  const second = await ask('Pay $90 to Example Ltd');
  // Approval ids are base64url; match any link but the first one.
  const firstId = new URL(link).searchParams.get('id')!;
  const otherLink = new RegExp(String.raw`(https:\/\/\S+\/oauth\/bc-approve\?id=(?!${firstId}(?![\w-]))[\w-]+)`);
  const secondLink = await waitForEmailLink(request, email, otherLink);
  await page.goto(secondLink);
  expect(new URL(page.url()).pathname).toBe('/oauth/bc-approve');
  await expect(page.getByText('Pay $90 to Example Ltd')).toBeVisible();
  await page.locator('button[value="deny"]').click();
  await expect(page.locator('h2')).toHaveText('Denied');
  expect((await poll(second)).body.error).toBe('access_denied');
});
