"use strict";
// Offline fixture, no real profile, extension installation or provider traffic.
const assert = require("node:assert/strict");
const {execFileSync} = require("node:child_process");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const {chromium} = require("playwright");
const {probeEvidence} = require("./capture.js");

const binding = {account_key:"demo", conversation_id:"chart", task:"render", response:"sample", order:2, version:1};
const html = body => '<style>model-response,message-content,remy-confirmation-card-v2,tool-call-card{display:block}</style>' +
  '<model-response data-message-id="sample">' + body + '</model-response>';
const controls = '<button data-testid="confirmation-primary-button-0">Yes</button>' +
  '<button data-testid="confirmation-secondary-button-0">No</button>';

async function observe(done) {
  const browser = await chromium.launch({executablePath:process.env.CHROME_PATH});
  try {
    const page = await browser.newPage({offline:true});
    await page.setContent(html(done ? '<message-content>SKY-42</message-content>' :
      '<message-content>stream</message-content><model-thoughts>excluded</model-thoughts>' +
      '<remy-confirmation-card-v2 id="one"><gem-banner class="remy-confirmation-card-v2">' + controls +
      '</gem-banner></remy-confirmation-card-v2><div data-card-id="two">' + controls + '</div>' +
      '<div data-card-id="closed"><button disabled>Yes</button><button>No</button></div>' +
      '<div data-card-id="hidden" style="display:none">' + controls + '</div>' +
      '<tool-call-card data-call-id="read">untrusted payload</tool-call-card>'));
    await page.addScriptTag({path:path.join(__dirname, "capture.js")});
    await page.evaluate(() => {window.clicks = 0;document.addEventListener("click", () => window.clicks++);});
    const read = changes => page.evaluate(([bound, delta]) =>
      captureVisible(document.querySelector("model-response"), bound, {...bound,...delta}), [binding,changes]);
    for (const key of ["account_key", "conversation_id", "task"]) assert.deepEqual(await read({[key]:"other"}), []);
    const events = await read({streaming:false});
    assert.equal(await page.evaluate(() => window.clicks), 0);
    if (done) {
      assert.deepEqual(await read({streaming:true}), []);
      assert.deepEqual(events.map(e => e.text), ["SKY-42"]);
    } else {
      assert.deepEqual(events.map(e => e.kind), ["permission","permission","tool"]);
      assert.doesNotMatch(JSON.stringify(events), /stream|untrusted|excluded/);
      await page.evaluate(() => {document.querySelector("remy-confirmation-card-v2").removeAttribute("id");});
      assert.deepEqual((await read({streaming:false})).map(e => e.kind), ["gap","permission","tool"]);
    }
    return events;
  } finally {await browser.close();}
}

async function run() {
  const marker = "SAMPLE-END";
  const prompt = "Return " + marker;
  const tree = prompt + "\n分离器\nID: userMessage.expandButton, Description: " + prompt +
    "\n文本输入区 result\n" + marker + "\n按钮 ID: thumb-up-unselected\n工具栏";
  const labels = ["first", "second", "third"];
  const evidence = probeEvidence(tree,prompt,marker,labels);
  assert.deepEqual(evidence, {stepsSeen:3,stepsRetained:0,markerInReply:true});
  assert.equal(probeEvidence(tree.replace("\n"+marker+"\n","\n"),prompt,marker,labels).markerInReply,false);
  assert.equal(probeEvidence(tree,"another prompt",marker,labels),null);
  assert.equal(probeEvidence(tree.replace("分离器","分离器 ID: stop_button"),prompt,marker,labels),null);
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(),"web-replay-"));
  try {
    const binary = path.join(tmp,"replay");
    execFileSync("go",["build","-o",binary,"."],{cwd:__dirname});
    const invoke = (events,...args) => JSON.parse(execFileSync(binary,["-replay","-dir",tmp,...args],
      {input:events.map(e => JSON.stringify(e)).join("\n"),encoding:"utf8"}));
    const first = await observe(false);
    assert.deepEqual(invoke(first,"-offline"), []);
    // Both browsers are closed. Native evidence without an absolute turn
    // ID stays a receipt, never a second copy of the assistant turn.
    const native = {account_key:binding.account_key, conversation_id:binding.conversation_id,
      task:binding.task, id:"probe:result", order:2, version:1, kind:"receipt", origin:"native",
      text:JSON.stringify(evidence), observed_ms:Date.now()};
    const recovered = invoke([native]);
    assert.deepEqual(recovered.map(e=>e.kind),["permission","permission","tool","receipt"]);
    assert.deepEqual(JSON.parse(recovered.at(-1).text),evidence);
    const last = await observe(true);
    const merged = invoke([...first,...last]);
    assert.deepEqual(merged.map(e=>e.kind),["permission","permission","tool","receipt","assistant"]);
    assert.deepEqual(invoke([]),merged);
    console.log("OK: 2 browser processes, 4 replay processes, 2 pending cards, 0 clicks, 1 offline receipt, 1 late reply");
  } finally {fs.rmSync(tmp,{recursive:true,force:true});}
}
run().catch(err=>{console.error(err);process.exitCode=1;});
