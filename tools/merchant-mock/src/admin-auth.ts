/**
 * Cloudflare Access authentication for the protected admin surface.
 *
 * The Worker verifies the Access JWT (`Cf-Access-Jwt-Assertion`, with the
 * `CF_Authorization` cookie as a fallback) using RS256 against the team's
 * JWKS. Browser sessions are allowed by verified `email`; service tokens are
 * allowed by their `common_name` claim.
 *
 * The only development bypass is `ENVIRONMENT=local` **and** a loopback
 * hostname (`localhost`/`127.0.0.1`). It can never apply in production and
 * never applies to a non-loopback host even in local mode.
 *
 * No token, cookie value or raw Authorization header is ever logged. Error
 * messages are fixed and do not include the supplied credential.
 */

import {
  createRemoteJWKSet,
  jwtVerify,
  type JWK,
  type JWTVerifyGetKey,
} from "jose";
import type { Env } from "./worker";

export type AdminAuthKind = "browser" | "service" | "local";

export interface AdminAuthSuccess {
  ok: true;
  /** Verified audit identity: browser email, service `common_name`, or `local-admin`. */
  actor: string;
  kind: AdminAuthKind;
}

export interface AdminAuthFailure {
  ok: false;
  status: number;
  code: number;
  message: string;
}

export type AdminAuthResult = AdminAuthSuccess | AdminAuthFailure;

export function hasValidAccessExpClaim(
  claims: Record<string, unknown>,
): boolean {
  return (
    typeof claims.exp === "number" && Number.isFinite(claims.exp)
  );
}

export interface AdminWriteSecurityFailure {
  status: number;
  code: number;
  message: string;
}

const LOOPBACK_HOSTS = new Set(["localhost", "127.0.0.1"]);

const MESSAGES = {
  missingToken: "缺少或无效的管理访问凭证",
  invalidToken: "管理访问凭证无效、已过期或签发方不匹配",
  emailForbidden: "当前邮箱无权访问管理控制台",
  serviceForbidden: "当前服务令牌无权访问管理控制台",
  badContentType: "管理写请求必须使用 application/json",
  crossOrigin: "跨源管理写请求被拒绝",
} as const;

/**
 * Test-only injection point. Production resolves the JWKS from
 * `${TEAM_DOMAIN}/cdn-cgi/access/certs` and caches it. Tests generate a local
 * RSA keypair and install its public JWK here.
 */
let injectedVerifyKey: CryptoKey | JWK | null = null;

export function __setAdminVerificationKeyForTest(
  key: CryptoKey | JWK | null,
): void {
  injectedVerifyKey = key;
}

const remoteJwks = new Map<string, JWTVerifyGetKey>();

function normalizeIssuer(teamDomain: string | undefined): string | null {
  const raw = (teamDomain ?? "").trim();
  if (!raw) return null;
  if (/^https?:\/\//i.test(raw)) {
    return raw.replace(/\/+$/, "");
  }
  return `https://${raw}`;
}

function getVerifyKey(
  issuer: string,
): CryptoKey | JWK | JWTVerifyGetKey {
  if (injectedVerifyKey) return injectedVerifyKey;

  let getter = remoteJwks.get(issuer);
  if (!getter) {
    getter = createRemoteJWKSet(
      new URL(`${issuer}/cdn-cgi/access/certs`),
    );
    remoteJwks.set(issuer, getter);
  }
  return getter;
}

/** Comma/whitespace separated allowlist. Emails are compared case-insensitively. */
export function splitAdminList(
  value: string | undefined,
  options: { lowercase?: boolean } = {},
): Set<string> {
  const items = (value ?? "")
    .split(/[\s,]+/)
    .map((item) => item.trim())
    .filter((item) => item.length > 0);
  return new Set(
    options.lowercase ? items.map((item) => item.toLowerCase()) : items,
  );
}

function extractAccessToken(request: Request): string | null {
  const header = request.headers
    .get("cf-access-jwt-assertion")
    ?.trim();
  if (header) return header;

  const cookie = request.headers.get("cookie");
  if (!cookie) return null;

  const match = cookie.match(
    /(?:^|;\s*)CF_Authorization=([^;]+)/i,
  );
  if (!match?.[1]) return null;
  try {
    return decodeURIComponent(match[1]);
  } catch {
    return match[1];
  }
}

/**
 * Local development bypass. Both conditions must hold: local environment and
 * an exact loopback hostname. The `Host`/URL port is ignored (wrangler dev
 * uses a non-default port).
 */
export function isLocalAdminRequest(
  request: Request,
  env: Pick<Env, "ENVIRONMENT">,
): boolean {
  if (env.ENVIRONMENT !== "local") return false;
  let hostname: string;
  try {
    hostname = new URL(request.url).hostname.toLowerCase();
  } catch {
    return false;
  }
  return LOOPBACK_HOSTS.has(hostname);
}

export async function authenticateAdmin(
  request: Request,
  env: Env,
): Promise<AdminAuthResult> {
  if (isLocalAdminRequest(request, env)) {
    return { ok: true, actor: "local-admin", kind: "local" };
  }

  const token = extractAccessToken(request);
  if (!token) {
    return {
      ok: false,
      status: 401,
      code: 40101,
      message: MESSAGES.missingToken,
    };
  }

  const issuer = normalizeIssuer(env.TEAM_DOMAIN);
  const audience = (env.POLICY_AUD ?? "").trim();
  if (!issuer || !audience) {
    // Fail closed: a production admin deployment without Access config must
    // not accept tokens, even if the signature would otherwise verify.
    return {
      ok: false,
      status: 401,
      code: 40101,
      message: MESSAGES.invalidToken,
    };
  }

  let claims: Record<string, unknown>;
  try {
    const verified = await jwtVerify(token, getVerifyKey(issuer), {
      issuer,
      audience,
      algorithms: ["RS256"],
    });
    claims = verified.payload as Record<string, unknown>;
  } catch {
    // Signature, issuer, audience, expiry and not-before failures all map to
    // the same fixed message. No token details are echoed.
    return {
      ok: false,
      status: 401,
      code: 40101,
      message: MESSAGES.invalidToken,
    };
  }

  if (!hasValidAccessExpClaim(claims)) {
    return {
      ok: false,
      status: 401,
      code: 40101,
      message: MESSAGES.invalidToken,
    };
  }

  const serviceIds = splitAdminList(env.ADMIN_SERVICE_TOKEN_IDS);
  const commonName = claims.common_name;
  if (typeof commonName === "string" && commonName.trim().length > 0) {
    const id = commonName.trim();
    if (!serviceIds.has(id)) {
      return {
        ok: false,
        status: 403,
        code: 40301,
        message: MESSAGES.serviceForbidden,
      };
    }
    return { ok: true, actor: id, kind: "service" };
  }

  const emails = splitAdminList(env.ADMIN_EMAILS, { lowercase: true });
  const email =
    typeof claims.email === "string"
      ? claims.email.trim().toLowerCase()
      : "";
  if (!email || !emails.has(email)) {
    return {
      ok: false,
      status: 403,
      code: 40301,
      message: MESSAGES.emailForbidden,
    };
  }
  return { ok: true, actor: email, kind: "browser" };
}

function isJsonContentType(request: Request): boolean {
  const contentType = request.headers.get("content-type");
  if (!contentType) return false;
  const mediaType = contentType.split(";")[0]?.trim().toLowerCase();
  return mediaType === "application/json";
}

/**
 * CSRF / content-type guard for admin writes.
 *
 * Browser sessions rely on the Access cookie and are therefore protected by
 * Same-Origin checks plus the JSON content-type (a cross-origin HTML form
 * cannot send `application/json`). Service tokens are sent explicitly by a
 * machine client and are exempt from the browser Origin/Sec-Fetch-Site
 * checks because they do not carry ambient browser credentials and thus have
 * no CSRF surface. They still must authenticate and send JSON.
 */
export function checkAdminWriteSecurity(
  request: Request,
  kind: AdminAuthKind,
): AdminWriteSecurityFailure | null {
  if (!isJsonContentType(request)) {
    return {
      status: 400,
      code: 40001,
      message: MESSAGES.badContentType,
    };
  }

  if (kind === "browser") {
    const secFetchSite = request.headers
      .get("sec-fetch-site")
      ?.trim()
      .toLowerCase();
    if (secFetchSite === "cross-site") {
      return {
        status: 403,
        code: 40301,
        message: MESSAGES.crossOrigin,
      };
    }

    const origin = request.headers.get("origin");
    if (origin) {
      try {
        const requestHost = new URL(request.url).host;
        if (new URL(origin).host !== requestHost) {
          return {
            status: 403,
            code: 40301,
            message: MESSAGES.crossOrigin,
          };
        }
      } catch {
        return {
          status: 403,
          code: 40301,
          message: MESSAGES.crossOrigin,
        };
      }
    }
  }

  return null;
}
