#!/usr/bin/env node
// Compatibility entry point: O01 uses one implementation and one set of gates.
// Usage: node scripts/o01-release-bench.mjs BINARY [ROUNDS=3] [IDLE_SECONDS=60] [SAMPLES=30]
await import("./benchmark.mjs");
