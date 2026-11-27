// The token refresh that runs on a timer while a page is open.
import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { root } from "./harness.mjs";

// loadSession runs session.js with the template values filled in, a token
// endpoint answering status, and timers that only run when asked to.
function loadSession(status) {
    const source = fs.readFileSync(path.join(root, "web", "js", "session.js"), "utf8")
        .replace(/\{\{[^}]*\}\}/g, "null");
    const timers = [];
    const context = {
        P: {},
        URLSearchParams,
        navigator: {},
        document: { cookie: "" },
        window: { location: { origin: "https://wishes.example.com", href: "/" } },
        sessionStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
        setTimeout(fn) { timers.push(fn); return timers.length; },
        clearTimeout() {},
        fetch() {
            if (status === 0) {
                return Promise.reject(new Error("offline"));
            }
            return Promise.resolve({ ok: false, status, json: () => Promise.resolve({}) });
        },
    };
    vm.createContext(context);
    vm.runInContext(source, context);
    context.authorizeFlows = 0;
    vm.runInContext("startAuthorizeFlow = function() { authorizeFlows++; };", context);
    return { context, timers };
}

async function runScheduledRefresh(status) {
    const { context, timers } = loadSession(status);
    vm.runInContext("startSessionRefreshTimer();", context);
    assert.equal(timers.length, 1);
    timers.shift()();
    await new Promise((resolve) => setImmediate(resolve));
    return { context, timers };
}

for (const status of [400, 401]) {
    test(`a scheduled refresh refused with ${status} starts the sign-in flow`, async () => {
        const { context, timers } = await runScheduledRefresh(status);
        assert.equal(context.authorizeFlows, 1);
        assert.equal(timers.length, 0, "no further refresh is scheduled");
    });
}

for (const status of [0, 429, 500]) {
    test(`a scheduled refresh failing with ${status || "no answer"} is retried later`, async () => {
        const { context, timers } = await runScheduledRefresh(status);
        assert.equal(context.authorizeFlows, 0);
        assert.equal(timers.length, 1, "another refresh is scheduled");
    });
}
