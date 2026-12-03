// Exercise the built package, so stale exports and bundle drift are observable.
import React from "../../../sdk/ui/node_modules/react/index.js";
import { createRoot } from "../../../sdk/ui/node_modules/react-dom/client.js";
import { createContentKitClient, resolveInlineImageReferences } from "../../../sdk/ui/dist/client.js";
import { ContentKitProvider } from "../../../sdk/ui/dist/react/provider.js";
import { useContentDetail } from "../../../sdk/ui/dist/react/detail.js";
import { useFavorite } from "../../../sdk/ui/dist/react/engagement.js";
import { useLatestComments } from "../../../sdk/ui/dist/react/comments.js";
import "../../../sdk/ui/dist/styles.css";
import { ChannelFeed, Comments, RepostButton, ContentEditor, PollEditor, EntityEditor } from "../../../sdk/ui/dist/index.js";

let fixture, bearer, currentViewer, client, root;
const target = () => ({ type: "contents", id: fixture.item });
function FavoriteView() {
  const state = useFavorite(target());
  window.favoriteSamples ??= [];
  window.favoriteSamples.push({viewer:currentViewer,loading:state.loading,favorited:state.favorited,error:state.error?.code});
  return React.createElement("output", { id: "favorite", "data-viewer": currentViewer, "data-loading": String(state.loading) }, state.error?.code ?? String(state.favorited));
}
function VersionReader({ version }) {
  const detail = useContentDetail(fixture.item, { version, language: "en" });
  return React.createElement("output", { id: "version-reader", "data-loading": String(detail.loading), "data-version": detail.version?.id }, detail.content?.body ?? "");
}
function LatestFeed({ pageSize }) {
  const feed = useLatestComments({ pageSize });
  window.latestFeed = feed;
  return React.createElement("output", { id: "latest-feed" }, feed.items.map((item) => item.id).join(","));
}
function render() {
  root ??= createRoot(document.querySelector("#root"));
  root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer }, React.createElement(FavoriteView)));
}
window.critical = {
  initialize(input) { fixture=input; bearer=input.aliceToken; currentViewer=input.alice; client=createContentKitClient({baseUrl:"/content",token:()=>bearer}); window.client=client; },
  mount() { render(); },
  postComment(body) { return client.comments.create(target(), { body, language: "en" }); },
  mountComments() {
    root ??= createRoot(document.querySelector("#root"));
    root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer, language: "en" }, React.createElement(Comments, { item: target(), language: "en" })));
  },
  mountLatestComments(pageSize) {
    root ??= createRoot(document.querySelector("#root"));
    root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer, language: "en" }, React.createElement(LatestFeed, { pageSize })));
  },
  // Loads the feed until it ends: after each load, its items and whether it says more follow.
  async walkLatestComments() {
    const settled = async (ok) => {
      const deadline = Date.now() + 20000;
      while (!(window.latestFeed && ok(window.latestFeed))) {
        if (Date.now() > deadline) throw Error("latest feed did not settle");
        await new Promise((resolve) => setTimeout(resolve, 20));
      }
    };
    const shown = () => ({ ids: window.latestFeed.items.map((item) => item.id), hasMore: window.latestFeed.hasMore });
    await settled((feed) => !feed.loading);
    const loads = [shown()];
    while (window.latestFeed.hasMore) {
      if (loads.length > 10) throw Error("latest feed never ended");
      const before = window.latestFeed;
      await before.loadMore();
      await settled((feed) => feed !== before && !feed.loadingMore);
      loads.push(shown());
    }
    if (window.latestFeed.error) throw Error(`latest feed failed: ${window.latestFeed.error.code}`);
    return loads;
  },
  mountPollEditor() {
    root ??= createRoot(document.querySelector("#root"));
    root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer, language: "en" }, React.createElement(PollEditor, { poll: fixture.poll })));
  },
  async votePoll() {
    const voter=createContentKitClient({baseUrl:"/content",token:()=>fixture.bobToken});
    const poll=await voter.polls.get(fixture.poll);
    return voter.polls.vote(poll.id,poll.options[0].id);
  },
  mountVersionEditor() {
    root ??= createRoot(document.querySelector("#root"));
    root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer, language: "en" },
      React.createElement(ContentEditor, { id: fixture.item, kind: "article", languages: [{value:"en",label:"English"},{value:"zh",label:"Chinese"}] })));
  },
  inlineImages() {
    const id="i-11111111-1111-4111-8111-111111111111", missing="i-22222222-2222-4222-8222-222222222222";
    const html=`<p>keep literal contentkit:${id}</p><img src="contentkit:${id}" alt="version image"><img src="contentkit:${missing}">`;
    const inspect=(value)=>{const doc=new DOMParser().parseFromString(value,"text/html");return {text:doc.querySelector("p").textContent,sources:[...doc.querySelectorAll("img")].map(image=>image.getAttribute("src")),handlers:[...doc.querySelectorAll("img")].map(image=>image.getAttribute("onerror"))};};
    const en=`/english.png?sig=a&hint="quoted"`, zh="/chinese.png?sig=other";
    const plainHTML='<p>Plain &amp; unchanged</p><img src="/ordinary.png?a=1&amp;b=2">';
    const quill=JSON.stringify({ops:[{insert:{image:`contentkit:${id}`}},{insert:{image:`contentkit:${missing}`}},{insert:`literal contentkit:${id}`} ]});
    return {
      en:inspect(resolveInlineImageReferences(html,{[id]:en})),
      zh:inspect(resolveInlineImageReferences(html,{[id]:zh})),
      unsafe:["javascript:alert(1)","data:image/svg+xml,<svg/>","//example.test/image.png","/\\example.test/image.png"].map(url=>inspect(resolveInlineImageReferences(html,{[id]:url}))),
      plain:resolveInlineImageReferences(plainHTML,{}),plainHTML,
      quill:JSON.parse(resolveInlineImageReferences(quill,{[id]:zh},"quill")),
      enURL:en,zhURL:zh,id,
    };
  },
  async mountEntityEditor() {
    const [tag]=await client.entities.create([{kind:"tag",slug:`browser-conflict-${Date.now()}`,names:[{language:"en",kind:"name",name:"Browser conflict"}]}]);
    root ??= createRoot(document.querySelector("#root"));
    root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer, language: "en" }, React.createElement(EntityEditor, { id: tag.id, kind: "tag", management: true })));
    return tag.id;
  },
  // Another editor's session saves an alias while this one edits.
  async renameElsewhere(id) {
    const other=createContentKitClient({baseUrl:"/content",token:()=>fixture.aliceToken});
    const current=await other.entities.getForManagement(id,"en");
    await other.entities.update(id,{names:[...current.names,{language:"en",kind:"alias",name:"Elsewhere alias"}],revision:current.revision});
  },
  // Another editor's session saves an edition's text while this one edits it.
  async editElsewhere(version) {
    const other=createContentKitClient({baseUrl:"/content",token:()=>fixture.aliceToken});
    const current=await other.contents.version(version,"en");
    await other.contents.updateVersion(version,{text:{...current.text,en:{...current.text.en,title:"Other editor's title"}},revision:current.revision});
  },
  async entityNames(id) { return (await client.entities.getForManagement(id,"en")).names.map(n=>n.name); },
  mountVersionReader(version) {
    root ??= createRoot(document.querySelector("#root"));
    root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer, language: "en" }, React.createElement(VersionReader, {version})));
  },
  mountChannel() {
    root ??= createRoot(document.querySelector("#root"));
    root.render(React.createElement(ContentKitProvider, { client, viewer: currentViewer, language: "en" },
      React.createElement(React.Fragment, null,
        React.createElement(RepostButton, { contentId: fixture.item, originalChannelId: fixture.originalChannel }),
        React.createElement(ChannelFeed, { channelId: fixture.destination, query: { language: "en" }, empty: React.createElement("p", { id: "empty-channel" }, "Empty channel") }))));
  },
  async uploadChannelImage() {
    const ref=client.channels.folder(fixture.destination);
    if(ref.kind!=="channel"||ref.id!==fixture.destination)throw Error("channel media reference changed identity");
    const blob=await(await fetch("/fixture.png")).blob();
    const updated=await client.channels.uploadImage(fixture.destination,"avatar",new File([blob],"avatar.png",{type:"image/png"}),{timeout:20000});
    if(!updated.avatar?.renditions?.length)throw Error("channel avatar did not complete processing");
    return updated.id;
  },
  switchToBob() {
    window.leaks=[];
    window.observer=new MutationObserver(()=>{const view=document.querySelector("#favorite");if(view?.dataset.viewer===fixture.bob&&view.textContent==="true")window.leaks.push(view.textContent);});
    window.observer.observe(document.querySelector("#root"),{subtree:true,childList:true,characterData:true,attributes:true});
    bearer=fixture.bobToken; currentViewer=fixture.bob; render();
  },
  switchScope() { bearer=fixture.bobToken;client.setReadScope("bob"); },
  async binding() {
    const created=await client.contents.create({kind:"article",versions:[{languages:["en"],text:{en:{title:"Browser Straße & slash / query?",body:"Browser body"}}}]});
    const byVersion=await client.contents.getByVersion(created.versions[0].id);
    if(byVersion.id!==created.id || byVersion.body!=="Browser body")throw Error("TS exact version/body binding lost");
    const events=[];const stop=client.subscribe(event=>events.push(event));
    try { await client.contents.create({kind:"unknown-kind",versions:[{languages:["en"],text:{en:{title:"must refuse"}}}]});throw Error("invalid kind accepted"); }
    catch(error) { if(error.status!==400 || error.code!=="invalid_request")throw error; }
    stop();if(events.length)throw Error("failed mutation emitted success");
    return created.id;
  },
  beginMutation() { client.setReadScope("alice");window.changes=[];client.subscribe((change,scope)=>window.changes.push({change,scope}));window.mutation=client.favorites.set(target(),false); },
  async finishMutation() { await window.mutation;return window.changes; },
  beginCancellation() { window.abort=new AbortController();window.cancelled=client.contents.get(fixture.item,undefined,window.abort.signal).then(()=>({code:"unexpected_success"}),error=>({code:error.code,status:error.status})); },
  cancel() {window.abort.abort();},
  async cancellation() {return window.cancelled;},
  async imageUpload() {
    const created=await client.contents.create({kind:"gallery",versions:[{languages:["en"],text:{en:{title:"Browser accepted draft"}}}]});
    const ref={kind:"gallery",id:created.versions[0].id};
    const blob=await (await fetch("/fixture.png")).blob();
    await client.media.put(new File([blob],"one.png",{type:"image/png"}),{ref,path:"pages/one.png",timeout:20000});
    const read=await client.media.read(ref,{editor:true});
    const output=read.files.find(file=>file.path==="reader/one.webp");
    if(!output?.url || output.w!==48 || output.h!==32)throw Error("TS ingest missing actual image output");
    return created.id;
  },
  async stableErrors() {
    const anonymous=createContentKitClient({baseUrl:"/content"});
    try {await anonymous.favorites.mine();throw Error("anonymous private listing accepted");}
    catch(error) {if(error.status!==401||error.code!=="unauthorized"||!error.refusal)throw error;}
    const created=await client.contents.create({kind:"gallery",versions:[{languages:["en"],text:{en:{title:"Typed upload refusal"}}}]});
    try {await client.media.api.presign({ref:{kind:"gallery",id:created.versions[0].id},path:"pages/large.png",type:"image/png",size:2097152,sha256:"ab".repeat(32)});throw Error("oversize upload accepted");}
    catch(error) {if(error.status!==413||error.code!=="too_large"||error.transient||!error.refusal)throw error;return {status:error.status,code:error.code,details:error.details};}
  },
};
