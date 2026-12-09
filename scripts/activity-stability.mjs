import assert from "node:assert/strict";

export async function verifyActivityStability(page, call, existingCard, existingID){
  const titleCard=marker=>page.locator(".rt-command").filter({has:page.locator(".rt-command-title",{hasText:marker})});
  const parentGroup=card=>card.locator("xpath=ancestor::details[contains(@class,'rt-activity-group')]");
  const snapshot=async locator=>locator.elementHandle();
  const assertSame=async (handle,locator,message)=>{
    const next=await locator.elementHandle();
    assert.ok(await handle.evaluate((n,other)=>n===other&&n.isConnected,next),message);
  };

  const original=await snapshot(existingCard), group=await snapshot(parentGroup(existingCard));
  const result=existingCard.locator(".rt-invocation").filter({hasText:"exec ·"}).locator(".rt-payload").last(), resultNode=await snapshot(result);
  const resultText=await result.textContent();
  await existingCard.locator(":scope > summary").hover();
  const terminalSnapshot=page.waitForResponse(async response=>{
    if(new URL(response.url()).pathname!=="/api/v1/plugins/routing/activity"||!response.ok())return false;
    const data=await response.json();
    return data.jobs.some(job=>job.command==="printf TRACE_NEW_2"&&job.state==="succeeded");
  });
  for(let i=0;i<3;i++){
    await call("/tools/exec",{workspace:"eventfixture",command:"printf TRACE_NEW_"+i,yield_ms:2000});
  }
  await terminalSnapshot;
  assert.equal(await titleCard("TRACE_NEW_2").count(),0,"new commands must wait while the reading area is hovered");
  await page.mouse.move(1,1);
  await titleCard("TRACE_NEW_2").locator(".rt-command-status").filter({hasText:"已完成"}).waitFor({state:"attached"});
  await assertSame(original,existingCard,"new independent commands replaced historical command DOM");
  await assertSame(group,parentGroup(existingCard),"new commands replaced the historical activity group");
  await assertSame(resultNode,result,"new commands replaced the selected response");
  assert.equal(await result.textContent(),resultText);
  assert.ok(await existingCard.evaluate(n=>n.open));
  assert.ok(await parentGroup(existingCard).evaluate(n=>n.open));

  const oldExec=existingCard.locator(".rt-invocation").filter({hasText:"exec ·"});
  if(!(await oldExec.evaluate(n=>n.open)))await oldExec.locator(":scope > summary").click();
  await oldExec.locator(".rt-payload").first().waitFor();
  const execNode=await snapshot(oldExec),execPayload=await snapshot(oldExec.locator(".rt-payload").first());
  await call("/tools/io",{id:existingID,cursor:0,yield_ms:0});
  await existingCard.locator(".rt-invocation").nth(2).waitFor();
  await assertSame(execNode,oldExec,"new io replaced old nested call");
  await assertSame(execPayload,oldExec.locator(".rt-payload").first(),"new io replaced old nested payload");
  assert.ok(await oldExec.evaluate(n=>n.open),"new io collapsed old invocation");

  await page.mouse.move(1,1);
  await call("/tools/exec",{workspace:"eventfixture",command:"printf TRACE_LONG_HISTORY; seq 1 180",yield_ms:2000});
  const history=titleCard("TRACE_LONG_HISTORY");
  await page.waitForFunction(()=>{
    const cards=[...document.querySelectorAll(".rt-command")].filter(n=>n.querySelector(".rt-command-title")?.textContent.includes("TRACE_LONG_HISTORY"));
    return cards.length===1&&cards[0].querySelector(".rt-command-status")?.textContent.includes("已完成");
  });
  await history.waitFor({state:"attached"});
  const histGroup=parentGroup(history);
  if(!(await histGroup.evaluate(n=>n.open)))await histGroup.locator(":scope > summary").click();
  await history.locator(":scope > summary").click();
  const output=history.locator(".rt-output .rt-payload").first();
  await output.filter({hasText:"180"}).waitFor();
  const outputNode=await snapshot(output);
  await output.evaluate(n=>{n.scrollTop=140;n.scrollIntoView({block:"center"});});
  const scroll=await output.evaluate(n=>n.scrollTop);
  assert.ok(scroll>0,"fixture must have a scrollable log");
  const viewTop=await output.evaluate(n=>n.getBoundingClientRect().top);
  await page.mouse.move(1,1);
  for(let i=0;i<4;i++)await call("/tools/exec",{workspace:"eventfixture",command:"printf TRACE_SCROLL_"+i,yield_ms:2000});
  await titleCard("TRACE_SCROLL_3").locator(".rt-command-status").filter({hasText:"已完成"}).waitFor({state:"attached"});
  await assertSame(outputNode,output,"unrelated commands replaced the output");
  assert.equal(await output.evaluate(n=>n.scrollTop),scroll,"log reading position was lost");
  assert.ok(Math.abs(await output.evaluate(n=>n.getBoundingClientRect().top)-viewTop)<=4,"viewport jumped while reading history");

  const originalKey=await histGroup.getAttribute("data-key");
  const groupAnchor=await histGroup.locator(":scope > .rt-group-body > .rt-command").last().getAttribute("data-key");
  const [anchorActor,anchorNode,anchorID]=JSON.parse(groupAnchor);
  assert.notEqual(anchorID,existingID);
  const filter=async route=>{
    const response=await route.fetch();
    const data=await response.json();
    data.jobs=data.jobs.filter(j=>!(j.actor===anchorActor&&j.node===anchorNode&&j.id===anchorID));
    data.calls=data.calls.filter(r=>!(r.actor===anchorActor&&r.node===anchorNode&&r.handle===anchorID));
    await route.fulfill({response,json:data});
  };
  await page.route("**/api/v1/plugins/routing/activity",filter);
  await Promise.all([page.waitForResponse(r=>r.url().endsWith("/api/v1/plugins/routing/activity")),page.locator(".rt-refresh").click()]);
  await page.waitForTimeout(700);
  assert.equal(await histGroup.getAttribute("data-key"),originalKey,"history window eviction changed group identity");
  await assertSame(outputNode,output,"history window eviction replaced opened output");
  assert.ok(await history.evaluate(n=>n.open),"history window eviction collapsed history");
  await page.unroute("**/api/v1/plugins/routing/activity",filter);

  await history.locator(":scope > summary").click();
  await page.mouse.move(1,1);
  await call("/tools/exec",{workspace:"eventfixture",command:"printf TRACE_STAYS_CLOSED",yield_ms:2000});
  await titleCard("TRACE_STAYS_CLOSED").locator(".rt-command-status").filter({hasText:"已完成"}).waitFor({state:"attached"});
  assert.equal(await history.evaluate(n=>n.open),false,"new calls reopened explicitly collapsed history");
  console.log("✔ Activity stability: hover defers new rows, real exec/io, stable DOM, output and viewport scroll, history eviction, explicit collapse");
}
