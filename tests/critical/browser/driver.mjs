import assert from "node:assert/strict";
import { chromium } from "../../../sdk/ui/node_modules/@playwright/test/index.mjs";
import { resolveInlineImageReferences } from "../../../sdk/ui/dist/client.js";
const input=JSON.parse(process.env.CONTENTKIT_BROWSER_FIXTURE);
const scenarios=process.argv[2]==="batch" ? input : [{scenario:process.argv[2],fixture:input}];
const browser=await chromium.launch({headless:true, ...(process.env.CONTENTKIT_CRITICAL_CHROMIUM?{executablePath:process.env.CONTENTKIT_CRITICAL_CHROMIUM}:{})});
try {
  const receipts=[];
  for (const {scenario,fixture} of scenarios) {
  const context=await browser.newContext();
  try {
  const page=await context.newPage();
  const debug=[];
  const account=request=>{const bearer=request.headers().authorization;return bearer===`Bearer ${fixture.aliceToken}`?"alice":bearer===`Bearer ${fixture.bobToken}`?"bob":"other";};
  page.on("request",request=>{if(request.url().includes("/favorite"))debug.push({event:"request",method:request.method(),account:account(request)});});
  page.on("requestfailed",request=>{if(request.url().includes("/favorite"))debug.push({event:"failed",account:account(request),error:request.failure()?.errorText});});
  page.on("response",response=>{if(response.url().includes("/favorite"))debug.push({event:"response",status:response.status(),account:account(response.request())});});
  page.on("pageerror",error=>debug.push({event:"pageerror",error:String(error)}));
  await page.goto(fixture.url);
  await page.waitForFunction(()=>!!window.critical);
  await page.evaluate(input=>window.critical.initialize(input),fixture);
  // The test server holds the request: it reaches the real handler at once
  // and its response waits for release; an abort meanwhile ends it as usual.
  async function hold(path,method) {
    const armed=await page.request.post(`${fixture.url}/fixture/hold`,{data:{method,path}});
    assert.equal(armed.status(),204,"arm the server hold");
    const seen=page.request.get(`${fixture.url}/fixture/hold/seen`,{timeout:60000}).then(async response=>{
      assert.equal(response.status(),200,"the held request never reached the server");
      const held=await response.json();
      assert.equal(held.status,200,"delayed upstream must have succeeded");
      if(scenario==="CK-J29-S03")assert.equal(held.body.favorited,true,"held response must contain Alice's private state");
      if(scenario==="CK-J29-S04")assert.equal(held.body.favorited,false,"held write must already be accepted");
      if(scenario==="CK-J29-S05")assert.equal(held.body.id,fixture.item,"canceled read must have reached the real handler");
    });
    let release;
    const done=new Promise(resolve=>release=resolve)
      .then(()=>page.request.post(`${fixture.url}/fixture/hold/release`))
      .then(()=>page.request.get(`${fixture.url}/fixture/hold/done`,{timeout:60000}))
      .then(response=>assert.equal(response.status(),204,"the held request did not finish"));
    return {seen,release,done};
  }
  if(scenario==="CK-J30-S01") {
    await page.evaluate(()=>window.critical.mountPollEditor());
    const rows=page.locator('[data-ckui="poll-option"]');
    await rows.first().waitFor();
    const first=rows.nth(0).locator('input').first(), second=rows.nth(1).locator('input').first();
    assert.equal(await first.isEnabled(),true);
    const saved=page.waitForResponse(r=>r.request().method()==="PATCH"&&r.url().includes("/options/"));
    await second.fill("Autumn");await second.press("Enter");
    const accepted=await saved;assert.equal(accepted.status(),200,await accepted.text());
    const voted=await page.evaluate(()=>window.critical.votePoll());
    assert.equal(voted.total_votes,1);
    assert.equal(voted.options[1].label,"Autumn");
    const refused=page.waitForResponse(r=>r.request().method()==="PATCH"&&r.url().includes("/options/")&&r.status()===409);
    await first.fill("Changed after voting");await first.press("Enter");await refused;
    await page.getByText("Choices are locked because voting has started.",{exact:true}).waitFor();
    assert.equal(await first.isDisabled(),true);
    assert.equal(await second.isDisabled(),true);
    assert.equal(await first.inputValue(),"Summer");
    assert.equal(await page.getByRole("button",{name:"Add option",exact:true}).isDisabled(),true);
    const stored=await page.evaluate(id=>window.client.polls.get(id),fixture.poll);
    assert.equal(stored.options[0].label,"Summer");assert.equal(stored.options[1].label,"Autumn");assert.equal(stored.total_votes,1);
  } else if(scenario==="CK-J20-S13") {
    // The latest feed's hook reads past pages of comments the reader may not see, a few a load.
    await page.evaluate(size=>window.critical.mountLatestComments(size),fixture.pageSize);
    const loads=await page.evaluate(()=>window.critical.walkLatestComments());
    assert.deepEqual(loads,fixture.loads,"the hook ended early, or read past too many hidden pages in one load");
  } else if(scenario==="CK-J17-S06") {
    // Comment bodies are plain text: markup in one renders as its characters.
    const body='<img src=x onerror="window.ckInjected=1"><b>bold</b>';
    const posted=await page.evaluate(body=>window.critical.postComment(body),body);
    assert.equal(posted.body,body,"a comment body is stored as written");
    await page.evaluate(()=>window.critical.mountComments());
    const rendered=page.locator(`[data-comment="${posted.id}"]`);
    await rendered.getByText(body,{exact:true}).waitFor();
    assert.equal(await rendered.locator("img[onerror], b").count(),0,"a comment body became markup");
    assert.equal(await page.evaluate(()=>window.ckInjected),undefined,"a comment body ran script");
  } else if(scenario==="CK-J29-S11") {
    // A save sends the revision the edits were made against: another
    // editor's change since is refused and shown, never overwritten.
    const id=await page.evaluate(()=>window.critical.mountEntityEditor());
    const alias=page.getByPlaceholder("Aliases, separated by commas",{exact:true});
    await alias.waitFor();
    await alias.fill("Browser alias");
    await page.evaluate(id=>window.critical.renameElsewhere(id),id);
    const answered=page.waitForResponse(r=>r.request().method()==="PATCH"&&r.url().endsWith(`/entities/${id}`));
    await page.locator('[data-ckui="entity-save"] button').click();
    const answer=await answered;
    assert.equal(answer.status(),409,await answer.text());
    await page.getByText("This was changed elsewhere.",{exact:false}).waitFor();
    const names=await page.evaluate(id=>window.critical.entityNames(id),id);
    assert.ok(names.includes("Elsewhere alias"),"the stale save overwrote the other editor's alias");
    assert.ok(!names.includes("Browser alias"),"the stale save landed");
  } else if(scenario==="CK-J29-S02") {
    assert.match(await page.evaluate(()=>window.critical.binding()),/^[a-f0-9-]{36}$/);
  } else if(scenario==="CK-J29-S03") {
    const held=await hold(`/contents/${fixture.item}/favorite`,"GET");
    await page.evaluate(()=>window.critical.mount());await held.seen;
    await page.evaluate(()=>window.critical.switchToBob());
    held.release();await held.done;
    try {
    await page.waitForFunction(bob=>{const view=document.querySelector("#favorite");return view?.dataset.viewer===bob&&view.dataset.loading==="false"&&view.textContent==="false";},fixture.bob);
    } catch (error) {
      const rendered=await page.locator("#favorite").evaluate(view=>({text:view.textContent,viewer:view.dataset.viewer,loading:view.dataset.loading}));
      throw new Error(`Account-switch favorite did not settle: ${JSON.stringify({rendered,debug,samples:await page.evaluate(()=>window.favoriteSamples),leaks:await page.evaluate(()=>window.leaks)})}`,{cause:error});
    }
    // A fresh new-scope HTTP read confirms the rendered value is Bob's.
    assert.equal(await page.evaluate(id=>window.client.favorites.get({type:"contents",id}).then(x=>x.favorited),fixture.item),false);
    assert.deepEqual(await page.evaluate(()=>window.leaks),[],"Alice's late state appeared transiently in Bob's view");
  } else if(scenario==="CK-J29-S04") {
    const held=await hold(`/contents/${fixture.item}/favorite`,"DELETE");
    await page.evaluate(()=>window.critical.beginMutation());await held.seen;
    await page.evaluate(()=>window.critical.switchScope());held.release();
    const changes=await page.evaluate(()=>window.critical.finishMutation());
    assert.equal(changes.length,1);assert.equal(changes[0].scope,null);assert.equal(changes[0].change.type,"favorite.changed");
    await held.done;
  } else if(scenario==="CK-J29-S05") {
    const held=await hold(`/contents/${fixture.item}`,"GET");
    await page.evaluate(()=>window.critical.beginCancellation());await held.seen;
    await page.evaluate(()=>window.critical.cancel());held.release();
    assert.deepEqual(await page.evaluate(()=>window.critical.cancellation()),{code:"aborted",status:0});
    await held.done;
  } else if(scenario==="CK-J29-S06") {
    const error=await page.evaluate(()=>window.critical.stableErrors());assert.equal(error.status,413);assert.equal(error.code,"too_large");
  } else if(scenario==="CK-J09-S01") {
    assert.match(await page.evaluate(()=>window.critical.imageUpload()),/^[a-f0-9-]{36}$/);
  } else if(scenario==="CK-J29-S08") {
    assert.equal(await page.evaluate(()=>window.critical.uploadChannelImage()),fixture.destination);
    await page.evaluate(()=>window.critical.mountChannel());
    await page.locator("#empty-channel").waitFor();
    await page.getByRole("button", {name:"Repost",exact:true}).click();
    const dialog=page.getByRole("dialog");
    await dialog.getByRole("button", {name:"Repost",exact:true}).click();
    await dialog.waitFor({state:"hidden"});
    await page.locator('[data-ckui="card-title"]').filter({hasText:"Browser canonical original"}).waitFor();
    assert.match(await page.locator('[data-ckui="repost-context"]').innerText(),/Reposted by Destination channel/);
    const feed=await page.evaluate(id=>window.client.channels.contents(id),fixture.destination);
    assert.equal(feed.contents.length,1);
    assert.equal(feed.contents[0].id,fixture.item);
    assert.equal(feed.contents[0].channel.id,fixture.originalChannel);
    await page.getByRole("button", {name:"Remove repost",exact:true}).click();
    await dialog.getByRole("button", {name:"Remove repost",exact:true}).click();
    await dialog.waitFor({state:"hidden"});
    await page.locator("#empty-channel").waitFor();
    const original=await page.evaluate(id=>window.client.contents.get(id),fixture.item);
    assert.equal(original.id,fixture.item);
    assert.equal(original.channel_id,fixture.originalChannel);
    assert.equal(original.editor,false,"reposting must not grant editing authority");
  } else if(scenario==="CK-J29-S09") {
    const serverHTML='<img src="contentkit:i-11111111-1111-4111-8111-111111111111">';
    assert.equal(typeof DOMParser,"undefined");
    assert.equal(resolveInlineImageReferences(serverHTML,{}),serverHTML,"server rendering must not require DOMParser");
    const inline=await page.evaluate(()=>window.critical.inlineImages());
    assert.deepEqual(inline.en.sources,[inline.enURL,null]);
    assert.deepEqual(inline.zh.sources,[inline.zhURL,null]);
    for(const unsafe of inline.unsafe)assert.deepEqual(unsafe.sources,[null,null]);
    assert.equal(inline.plain,inline.plainHTML,"ordinary markup must remain unchanged");
    assert.deepEqual(inline.en.handlers,[null,null]);
    assert.equal(inline.en.text,`keep literal contentkit:${inline.id}`);
    assert.deepEqual(inline.quill.ops,[{insert:{image:inline.zhURL}},{insert:`literal contentkit:${inline.id}`}]);
    assert.deepEqual(JSON.parse(resolveInlineImageReferences(JSON.stringify({ops:[{insert:{image:`contentkit:${inline.id}`}}]}),{[inline.id]:inline.enURL},"quill")),{ops:[{insert:{image:inline.enURL}}]},"Quill resolution must also work during server rendering");
    await page.evaluate(()=>window.critical.mountVersionEditor());
    const title=page.getByRole("textbox",{name:"Title",exact:true});
    const body=page.getByRole("textbox",{name:"Body",exact:true});
    await page.waitForFunction(()=>document.querySelector('[aria-label="Body"]')?.value==="English body only");
    assert.equal(await title.inputValue(),"English edition");
    await page.getByRole("combobox",{name:"Versions",exact:true}).click();
    await page.getByRole("option",{name:"Chinese",exact:true}).click();
    await page.waitForFunction(()=>document.querySelector('[aria-label="Body"]')?.value==="中文内容");
    assert.equal(await title.inputValue(),"中文版本");
    await title.fill("中文编辑");await body.fill("只有中文更新");
    const saved=page.waitForResponse(response=>response.request().method()==="PATCH" && response.url().includes(`/versions/${fixture.zhVersion}`));
    await page.getByRole("button",{name:"Save",exact:true}).first().click();
    assert.equal((await saved).status(),200);
    await page.getByRole("combobox",{name:"Versions",exact:true}).click();
    await page.getByRole("option",{name:"English",exact:true}).click();
    await page.waitForFunction(()=>document.querySelector('[aria-label="Body"]')?.value==="English body only");
    assert.equal(await title.inputValue(),"English edition");
    const editions=await page.evaluate(async fixture=>({en:await window.client.contents.getByVersion(fixture.enVersion,"en"),zh:await window.client.contents.getByVersion(fixture.zhVersion,"zh")}),fixture);
    assert.equal(editions.en.body,"English body only");assert.equal(editions.zh.body,"只有中文更新");
    await page.evaluate(version=>window.critical.mountVersionReader(version),fixture.zhVersion);
    await page.waitForFunction(version=>{const el=document.querySelector("#version-reader");return el?.dataset.version===version&&el.dataset.loading==="false"&&el.textContent==="只有中文更新";},fixture.zhVersion);
    await page.evaluate(version=>window.critical.mountVersionReader(version),fixture.enVersion);
    await page.waitForFunction(version=>{const el=document.querySelector("#version-reader");return el?.dataset.version===version&&el.dataset.loading==="false"&&el.textContent==="English body only";},fixture.enVersion);
  } else if(scenario==="CK-J29-S12") {
    // A text save sends the revision its edits were made against: another
    // editor's save since is refused and shown, never overwritten.
    await page.evaluate(()=>window.critical.mountVersionEditor());
    const title=page.getByRole("textbox",{name:"Title",exact:true});
    await page.waitForFunction(()=>document.querySelector('[aria-label="Body"]')?.value==="English body only");
    await title.fill("Stale English title");
    await page.evaluate(version=>window.critical.editElsewhere(version),fixture.enVersion);
    const answered=page.waitForResponse(r=>r.request().method()==="PATCH"&&r.url().includes(`/versions/${fixture.enVersion}`));
    await page.getByRole("button",{name:"Save",exact:true}).first().click();
    const answer=await answered;
    assert.equal(answer.status(),409,await answer.text());
    await page.getByText("This was changed elsewhere.",{exact:false}).first().waitFor();
    const stored=await page.evaluate(fixture=>window.client.contents.getByVersion(fixture.enVersion,"en"),fixture);
    assert.equal(stored.title,"Other editor's title","the stale save overwrote the other editor's text");
  } else throw Error(`unknown browser scenario ${scenario}`);
  receipts.push({scenario,status:"passed"});
  } finally {await context.close();}
  }
  console.log(JSON.stringify(process.argv[2]==="batch" ? receipts : receipts[0]));
} finally {await browser.close();}
