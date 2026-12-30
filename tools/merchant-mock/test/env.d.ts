/// <reference types="@cloudflare/vitest-pool-workers" />

import type { Env } from "../src/worker";

declare module "cloudflare:test" {
  interface ProvidedEnv extends Env {}
}

declare global {
  declare module "*?raw" {
    const content: string;
    export default content;
  }
}
