import {readFileSync} from "node:fs";
import assert from "node:assert/strict";
import test from "node:test";
test("one tern geometry for web, website, native assets and animated wings",()=>{
 const svg=readFileSync("internal/gateway/web/favicon.svg","utf8");
 assert.equal(readFileSync("site/assets/favicon.svg","utf8"),svg);
 for(const id of ["far","tail","body","near"]) assert.ok(svg.includes('id="tern-'+id+'"'));
 assert.ok(readFileSync("site/index.html","utf8").includes('mask:url("./assets/favicon.svg")'));
 assert.ok(readFileSync("scripts/package-macos-app.sh","utf8").includes('internal/gateway/web/favicon.svg'));
 assert.ok(readFileSync("plugins/routing/web/client.js","utf8").includes('href:"/favicon.svg#tern-"+part'));
});

test("public website has no repository or download entry points during safety review",()=>{
 const html=readFileSync("site/index.html","utf8");
 assert.doesNotMatch(html,/https?:\/\/(?:api\.)?github\.com\//i);
 assert.doesNotMatch(html,/data-release-(?:asset|page)|browser_download_url|syncLatestGitHubRelease|git clone|make install/);
 assert.match(html,/id="availability"/);
 assert.match(html,/暂不开放公开下载/);
});
