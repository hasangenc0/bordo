import { defineConfig } from "cf/config";
import * as entrypoint from "./src/index.ts" with { type: "cf-worker" };

export default defineConfig({
  worker: {
    name: "bordo-oauth-bounce",
    entrypoint,
    compatibilityDate: "2026-12-01",
    domains: ["oauth.pairagent.com"],
  },
});
