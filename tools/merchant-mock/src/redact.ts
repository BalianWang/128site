/**
 * Domain-separated HMAC-SHA256 fingerprints.
 *
 * The raw value (for example an access/session token or an account id) is never
 * stored or logged; only its full 64-character hex digest is persisted. The
 * `domain` prefix separates fingerprints across fields so the same secret can
 * not be correlated between different record types.
 */
const encoder = new TextEncoder();

export async function hmacHex(
  pepper: string,
  domain: string,
  value: string,
): Promise<string> {
  const key = await crypto.subtle.importKey(
    "raw",
    encoder.encode(pepper),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const signature = await crypto.subtle.sign(
    "HMAC",
    key,
    encoder.encode(`${domain}${value}`),
  );
  return Array.from(new Uint8Array(signature), (byte) =>
    byte.toString(16).padStart(2, "0"),
  ).join("");
}
