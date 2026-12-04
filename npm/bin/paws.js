#!/usr/bin/env node
// Runs the paws binary with this process's arguments and exit code.
"use strict";

const fs = require("fs");
const { spawnSync } = require("child_process");
const { ensureBinary, setUp, BINARY } = require("../install.js");

// No binary yet means npm skipped the postinstall (--ignore-scripts, or npm 11's allow-scripts): download it and
// set up as the postinstall would have, the hook's copy of paws included, once.
const fresh = !fs.existsSync(BINARY);
ensureBinary().then(
  (bin) => {
    if (fresh) setUp(bin);
    const res = spawnSync(bin, process.argv.slice(2), { stdio: "inherit" });
    if (res.error) {
      console.error(`unbound-paws: ${res.error.message}`);
      process.exit(1);
    }
    process.exit(res.status === null ? 1 : res.status);
  },
  (err) => {
    console.error(`unbound-paws: could not install the paws binary: ${err.message}`);
    process.exit(1);
  }
);
