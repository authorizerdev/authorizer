// e2e-playground/tests/contact-proof-login.spec.ts
//
// Logins that owe more than one step, in a real browser. A code sent to an
// unverified email address or phone number proves that contact and nothing else:
// it is sent only after the right password, and an enrolled second factor is
// still asked for afterwards. Also the password reset by SMS, which removes an
// email address nobody confirmed.
//
// Runs in the `contact-verify` project against authorizer-contact-verify.
import { test, expect, APIRequestContext, Page } from '@playwright/test';
import * as OTPAuth from 'otpauth';
import crypto from 'node:crypto';
import { graphql } from '../fixtures/graphqlRequest';

const PASSWORD = 'Str0ngPassw0rd!';
const NEW_PASSWORD = 'N3wStr0ngPassw0rd!';
const SMS_SINK_BASE = process.env.SMS_SINK_BASE_URL || 'http://localhost:4100';
const MAILPIT_BASE = process.env.MAILPIT_BASE_URL || 'http://localhost:8025';
const ADMIN = { 'x-authorizer-admin-secret': process.env.AUTHORIZER_ADMIN_SECRET || 'e2e-admin-secret' };

const randomEmail = () => `contact-${crypto.randomUUID()}@example.com`;
const randomPhone = () => `+1415${crypto.randomInt(2000000, 9999999)}`;

type AdminUser = { id: string; email: string | null; phone_number: string | null; phone_number_verified: boolean };

async function admin<T>(request: APIRequestContext, baseURL: string, query: string, variables: object): Promise<T> {
  const res = await request.post(`${baseURL}/graphql`, { data: { query, variables }, headers: { Origin: baseURL, ...ADMIN } });
  const body = await res.json();
  if (body.errors || body.error) throw new Error(JSON.stringify(body));
  return body.data as T;
}

async function getUser(request: APIRequestContext, baseURL: string, match: Partial<AdminUser>): Promise<AdminUser> {
  const res = await admin<{ _users: { users: AdminUser[] } }>(
    request,
    baseURL,
    `query ($params: ListUsersRequest) { _users(params: $params) { users { id email phone_number phone_number_verified } } }`,
    { params: { pagination: { limit: 100, page: 1 } } }
  );
  const user = res._users.users.find((u) => Object.entries(match).every(([k, v]) => u[k as keyof AdminUser] === v));
  if (!user) throw new Error(`no user matching ${JSON.stringify(match)}`);
  return user;
}

// lastSMSCode returns the code of the latest SMS to `phone`, '' if there is none.
async function lastSMSCode(request: APIRequestContext, phone: string): Promise<string> {
  const res = await request.get(`${SMS_SINK_BASE}/sms/${encodeURIComponent(phone)}`);
  if (!res.ok()) return '';
  return /code is:\s*([A-Z0-9]{6})/.exec((await res.json()).message)?.[1] ?? '';
}

async function waitForNewSMSCode(request: APIRequestContext, phone: string, previous: string): Promise<string> {
  await expect
    .poll(async () => ![previous, ''].includes(await lastSMSCode(request, phone)), { timeout: 10_000 })
    .toBe(true);
  return lastSMSCode(request, phone);
}

async function signup(request: APIRequestContext, baseURL: string, params: { email?: string; phone_number?: string }) {
  await graphql(request, baseURL, `mutation ($params: SignUpRequest!) { signup(params: $params) { message } }`, {
    params: { ...params, password: PASSWORD, confirm_password: PASSWORD },
  });
}

const verifyOtp = `mutation ($params: VerifyOTPRequest!) { verify_otp(params: $params) { access_token } }`;

// signupWithTotp creates a user with an authenticator app whose phone number is
// unverified, as after an admin reset it. `code` is the last one texted so far.
async function signupWithTotp(request: APIRequestContext, baseURL: string, phone: string) {
  await signup(request, baseURL, { phone_number: phone });
  const code = await waitForNewSMSCode(request, phone, '');
  await graphql(request, baseURL, verifyOtp, { params: { phone_number: phone, otp: code } });
  await graphql(request, baseURL, `mutation ($params: LoginRequest!) { login(params: $params) { message } }`, {
    params: { phone_number: phone, password: PASSWORD },
  });
  const setup = await graphql<{ totp_mfa_setup: { authenticator_secret: string } }>(
    request,
    baseURL,
    `mutation ($params: OtpMfaSetupRequest) { totp_mfa_setup(params: $params) { authenticator_secret } }`,
    { params: { phone_number: phone } }
  );
  const totp = new OTPAuth.TOTP({ secret: OTPAuth.Secret.fromBase32(setup.totp_mfa_setup.authenticator_secret) });
  const done = await graphql<{ verify_otp: { access_token: string | null } }>(request, baseURL, verifyOtp, {
    params: { phone_number: phone, otp: totp.generate(), is_totp: true },
  });
  expect(done.verify_otp.access_token).toBeTruthy();
  const { id } = await getUser(request, baseURL, { phone_number: phone });
  await admin(request, baseURL, `mutation ($params: UpdateUserRequest!) { _update_user(params: $params) { id } }`, {
    // given_name: the mutation refuses a call that sets the verified flag alone.
    params: { id, phone_number_verified: false, given_name: 'Contact' },
  });
  return { totp, code };
}

async function submitLogin(page: Page, identifier: string, password: string) {
  await page.goto('/app');
  await page.locator('#authorizer-login-email-or-phone-number').fill(identifier);
  await page.locator('#authorizer-login-password').fill(password);
  await page.locator('form[name="authorizer-login-form"] button[type="submit"]').click();
}

async function submitCode(page: Page, code: string) {
  await page.locator('#authorizer-verify-otp').fill(code);
  await page.locator('form[name="authorizer-mfa-otp-form"] button[type="submit"]').click();
}

const signedIn = (page: Page) => page.getByText('Signed in as');

test.describe('Login that proves an unverified contact', () => {
  test('the texted code leads to the authenticator code, not to a session', async ({ page, request, baseURL }) => {
    const phone = randomPhone();
    const { totp, code } = await signupWithTotp(request, baseURL!, phone);
    // The code that confirmed the factor is spent; wait for the next period.
    const used = totp.generate();

    await submitLogin(page, phone, PASSWORD);
    await submitCode(page, await waitForNewSMSCode(request, phone, code));

    await expect(page.getByText(/one more step to finish signing in/)).toBeVisible();
    await expect(page.getByText(/enter recovery code/)).toBeVisible();
    await expect(page.locator('#authorizer-verify-otp')).toHaveValue('');
    await expect(signedIn(page)).toHaveCount(0);
    // Nor did the browser get a session behind the page's back.
    const session = await page.request.post(`${baseURL}/graphql`, {
      data: { query: '{ session { access_token } }' },
      headers: { Origin: baseURL! },
    });
    expect((await session.json()).errors, 'no session before the second factor').toBeTruthy();

    test.setTimeout(75_000);
    await expect.poll(() => totp.generate(), { timeout: 35_000 }).not.toBe(used);
    await submitCode(page, totp.generate());
    await expect(signedIn(page)).toBeVisible();
    expect((await getUser(request, baseURL!, { phone_number: phone })).phone_number_verified).toBe(true);
  });

  test('a wrong password shows an error and sends no code', async ({ page, request, baseURL }) => {
    const phone = randomPhone();
    const { code } = await signupWithTotp(request, baseURL!, phone);

    await submitLogin(page, phone, 'Wr0ngPassw0rd!');
    await expect(page.getByText(/invalid credentials/i)).toBeVisible();
    await expect(page.locator('#authorizer-verify-otp')).toHaveCount(0);
    expect((await page.context().cookies()).filter((c) => c.name.startsWith('mfa_session'))).toEqual([]);

    // SMS are sent after the answer: give a wrongly sent one time to arrive.
    await page.waitForTimeout(1_500);
    expect(await lastSMSCode(request, phone)).toBe(code);

    await submitLogin(page, phone, PASSWORD);
    await expect(page.locator('#authorizer-verify-otp')).toBeVisible();
    await waitForNewSMSCode(request, phone, code);
  });

  test('after a resend only the new code works', async ({ page, request, baseURL }) => {
    const phone = randomPhone();
    const { code } = await signupWithTotp(request, baseURL!, phone);

    await submitLogin(page, phone, PASSWORD);
    const first = await waitForNewSMSCode(request, phone, code);
    // This login page has no resend link; ask with the browser's own session.
    const resent = await page.request.post(`${baseURL}/v1/resend_otp`, {
      data: { phone_number: phone },
      headers: { Origin: baseURL! },
    });
    expect(resent.status(), await resent.text()).toBe(200);
    const second = await waitForNewSMSCode(request, phone, first);

    await submitCode(page, first);
    await expect(page.getByText(/invalid otp/i)).toBeVisible();
    await submitCode(page, second);
    await expect(page.getByText(/one more step to finish signing in/)).toBeVisible();
  });

  test('resend_otp without a login in progress is refused', async ({ request, playwright, baseURL }) => {
    const phone = randomPhone();
    const { code } = await signupWithTotp(request, baseURL!, phone);
    const stranger = await playwright.request.newContext();
    for (const [url, data] of [
      ['/v1/resend_otp', { phone_number: phone }],
      ['/graphql', { query: `mutation { resend_otp(params: { phone_number: "${phone}" }) { message } }` }],
    ] as const) {
      const res = await stranger.post(`${baseURL}${url}`, { data, headers: { Origin: baseURL! } });
      expect(await res.text()).toContain('your session has expired, please sign in again');
    }
    await new Promise((r) => setTimeout(r, 1_500));
    expect(await lastSMSCode(request, phone)).toBe(code);
    await stranger.dispose();
  });
});

test.describe('Password reset by SMS', () => {
  test('removes an email address nobody confirmed, and its owner cannot get back in', async ({
    page,
    request,
    baseURL,
  }) => {
    // A stranger signs up with the victim's number and their own mailbox.
    const email = randomEmail();
    const phone = randomPhone();
    await signup(request, baseURL!, { email, phone_number: phone });
    const { id } = await getUser(request, baseURL!, { phone_number: phone });
    // Signing up with both sends the link by mail and no SMS.
    expect(await lastSMSCode(request, phone)).toBe('');

    // The victim resets the password on the login page.
    await page.goto('/app');
    await page.getByText('Forgot Password?').click();
    await page.locator('#authorizer-forgot-password-email-or-phone-number').fill(phone);
    await page.locator('form[name="authorizer-forgot-password-form"] button[type="submit"]').click();
    await expect(page.locator('#authorizer-verify-otp')).toBeVisible();
    const code = await waitForNewSMSCode(request, phone, '');
    await page.locator('#authorizer-verify-otp').fill(code);
    await page.locator('#authorizer-reset-password').fill(NEW_PASSWORD);
    await page.locator('#authorizer-reset-confirm-password').fill(NEW_PASSWORD);
    await page.locator('form[name="authorizer-reset-password-form"] button[type="submit"]').click();
    await expect(page.locator('#authorizer-login-password')).toBeVisible();

    expect(await getUser(request, baseURL!, { id })).toMatchObject({ email: null, phone_number: phone });

    // The victim signs in with the number and the new password.
    await submitLogin(page, phone, NEW_PASSWORD);
    await page.getByRole('button', { name: 'Skip for now' }).click();
    await expect(signedIn(page)).toBeVisible();

    // The stranger's mailbox gets no reset link and signs nobody in.
    await graphql(request, baseURL!, `mutation ($params: ForgotPasswordRequest!) { forgot_password(params: $params) { message } }`, {
      params: { email },
    });
    await page.context().clearCookies();
    await submitLogin(page, email, PASSWORD);
    await expect(page.getByText(/invalid credentials/i)).toBeVisible();
    const mails = await (await request.get(`${MAILPIT_BASE}/api/v1/search`, { params: { query: `to:"${email}"` } })).json();
    for (const m of mails.messages ?? []) {
      const detail = await (await request.get(`${MAILPIT_BASE}/api/v1/message/${m.ID}`)).json();
      expect(detail.Text ?? '').not.toContain('/reset-password');
    }
  });
});
