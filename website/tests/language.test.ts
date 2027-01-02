import assert from "node:assert/strict";
import { test } from "node:test";
import { localizedPath } from "../lib/language.ts";

test("language changes preserve the page, query and fragment in both directions", () => {
  assert.equal(localizedPath("/zh?view=full", "en"), "/?view=full");
  for (const [en, zh] of [
    ["/", "/zh/"],
    ["/?view=full#features", "/zh/?view=full#features"],
    ["/en/docs/guide/?view=full#setup", "/zh/docs/guide/?view=full#setup"],
    ["/en/blog/zh/example/", "/zh/blog/zh/example/"],
  ]) {
    assert.equal(localizedPath(en, "zh"), zh);
    assert.equal(localizedPath(zh, "en"), en);
  }
});
