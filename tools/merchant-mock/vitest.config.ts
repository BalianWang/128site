import { defineWorkersConfig } from "@cloudflare/vitest-pool-workers/config";

export default defineWorkersConfig({
  test: {
    // The admin reset endpoint wipes shared test data. The Workers pool uses
    // one shared SQLite store (isolatedStorage:false); run files serially so
    // a reset cannot delete another file's in-flight orders.
    fileParallelism: false,
    poolOptions: {
      workers: {
        wrangler: {
          configPath: "./wrangler.jsonc",
        },
        // workerd opens Durable Object SQLite in WAL mode, leaving a
        // `-shm` sidecar. The pool's default per-task stacked-storage
        // snapshot copies a single `.sqlite` file and aborts on the sidecar.
        // Task 1 stateful tests use fresh DO IDs / unique keys, so shared
        // storage is acceptable; revisit per-task isolation if later tasks
        // need an empty global DO between cases (e.g. a checkpoint/close).
        isolatedStorage: false,
      },
    },
    coverage: {
      // The Workers pool runs test code in workerd, which has no
      // `node:inspector`; v8 coverage therefore cannot load
      // (`@vitest/coverage-v8` remains pinned per the task contract).
      // Istanbul instruments source at transform time and is the
      // supported provider for @cloudflare/vitest-pool-workers.
      provider: "istanbul",
      all: true,
      reporter: ["text", "json-summary"],
      include: ["src/**/*.ts"],
      thresholds: {
        lines: 90,
      },
    },
  },
});
