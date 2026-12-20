"use strict";

// Optional end-to-end test. Compile all three binaries first. Use a disposable
// browser, fake provider page, disposable h8c node and no peer discovery.
const assert = require("node:assert/strict");
const {execFileSync, spawn, spawnSync} = require("node:child_process");
const {once} = require("node:events");
const fs = require("node:fs");
const path = require("node:path");
const os = require("node:os");
const {setTimeout: wait} = require("node:timers/promises");
const {chromium} = require("playwright");
require("../shared.js");

async function until(read, what) {
  for (const end = Date.now()+10000; Date.now()<end; ) {
    if (read()) return;
    await wait(50);
  }
  throw new Error("timeout: " + what);
}

async function test(dir) {
  const {H8S_TEST_BIN:spine, H8C_TEST_BIN:archive, WEBCHAT_TEST_BIN:collector} = process.env;
  for (const binary of [spine,archive,collector]) assert.ok(binary && path.isAbsolute(binary));
  const env = {HOME:dir,PATH:dir,TMPDIR:dir,H8S_CONFIG_DIR:path.join(dir,"config"),
    H8S_DATA_DIR:path.join(dir,"data"),H8S_CACHE_DIR:path.join(dir,"cache"),HEBI8XC_DIR:path.join(dir,"node")};
  const cli = (bin,...args) => execFileSync(bin,args,{env, encoding:"utf8"}).trim();
  const flags = ["--data-dir",env.HEBI8XC_DIR];
  cli(archive,...flags,"name","fixture");
  const owner = JSON.parse(fs.readFileSync(path.join(env.HEBI8XC_DIR,"node.json"))).id;
  assert.ok(owner);
  cli(spine,"init","--root","sample","--node-id","test","--sync-transport","none");
  const file = path.join(env.H8S_CONFIG_DIR,"config.json");
  const cfg = JSON.parse(fs.readFileSync(file));
  cfg.source = {driver:"h8c",control_sock:path.join(env.HEBI8XC_DIR,"control.sock")};
  const account = "gemini:"+await Spine.digest("sample");
  cfg.web_archives = [{provider:"gemini",account_key:account,node_id:owner,new_only:true}];
  fs.writeFileSync(file, JSON.stringify(cfg));
  const token = cli(spine,"web","--print-token");
  const ext = path.resolve(__dirname,"..");
  const web = spawn(spine,["web","--listen","127.0.0.1:0"],{env,stdio:["ignore","pipe","inherit"]});
  let browser, node;
  try {
    const [chunk] = await once(web.stdout,"data",{signal:AbortSignal.timeout(8000)});
    const endpoint = chunk.toString().trim().split(" ").at(-1);
    browser = await chromium.launchPersistentContext(path.join(dir,"profile"),{
      headless:true,channel:"chromium",executablePath:process.env.CHROME_PATH,
      args:["--disable-extensions-except="+ext,"--load-extension="+ext,"--disable-background-networking"],
    });
    const worker = browser.serviceWorkers()[0] || await browser.waitForEvent("serviceworker",{timeout:8000});
    await worker.evaluate(pair=>chrome.storage.local.set({pair}),{endpoint,token});
    await browser.route("https://**/*",route=>route.fulfill({contentType:"text/html",body:`
      <button aria-label="Google Account" data-account-id="sample">Demo</button>
      <div class="ql-editor" contenteditable="true"></div>
      <button class="send-button">Send</button><main></main>
      <script>
      document.querySelector(".send-button").onclick=()=>{
        history.pushState({},"","/app/chart");
        document.querySelector("main").innerHTML='<user-query></user-query>';
        document.querySelector("user-query").textContent=document.querySelector(".ql-editor").innerText;
        // An optimistic bubble hydrates before the streaming control appears.
        setTimeout(()=>document.querySelector("user-query").dataset.messageId="q",300);
        setTimeout(()=>document.querySelector("main").insertAdjacentHTML("beforeend",
          '<model-response>partial</model-response><button class="stop-button">Stop</button>'),700);
      };
      </script>`}));
    const page = await browser.newPage();
    await page.goto("https://gemini.google.com/app");
    await until(()=>JSON.parse(fs.readFileSync(file)).web_accounts?.some(a=>a.account_key===account),"profile");
    await page.locator(".ql-editor").fill("Keep the chart");
    await page.click(".send-button");
    const root = path.join(env.H8S_DATA_DIR,"webchats");
    const entry = () => fs.existsSync(root) && fs.readdirSync(root,{recursive:true}).find(s=>s.endsWith("chart.jsonl"));
    await page.waitForSelector(".stop-button");
    await until(entry,"first submission during streaming");
    const rows = fs.readFileSync(path.join(root,entry()),"utf8").trim().split("\n").map(line=>JSON.parse(line));
    assert.equal(rows.length,1);
    assert.equal(rows[0].submitted,true);
    assert.equal(rows[0].turn_key,"user:q");
    assert.equal(rows[0].archive_node,owner);
    await browser.close();
    browser = null;
    // The local queue survives both a closed browser and an offline h8c.
    const offline = spawnSync(collector,[],{env,encoding:"utf8"});
    assert.equal(offline.status,1);
    assert.match(offline.stderr,/control\.sock/);
    assert.equal(JSON.parse(offline.stdout).captured,1);
    node=spawn(archive,[...flags,"up","--listen","127.0.0.1:0","--user","alice","--web","none",
      "--discover","none","--wake-db",path.join(dir,"none.db"),"--acp-dir",path.join(dir,"empty"),"--webchat"],{env,stdio:"ignore"});
    await until(()=>fs.existsSync(cfg.source.control_sock),"h8c");
    assert.equal(JSON.parse(cli(collector)).delivered,1);
    assert.equal(JSON.parse(cli(collector)).delivered,0);
    const matches=JSON.parse(cli(archive,...flags,"search","Keep the chart","--agent","webchat","--json"));
    assert.equal(matches.hits.length,1);
    const result=JSON.parse(cli(archive,...flags,"show",matches.hits[0].ref,"--json","--all"));
    assert.equal(result.messages.length,1);
    assert.equal(result.messages[0].text,"Keep the chart");
    assert.equal(result.messages[0].role,"user");
    assert.match(result.messages[0].web.legacy,/chart\.jsonl#L1$/);
    console.log("Gemini first submit -> browser exit -> offline queue -> h8c search/show, one anchored turn");
  } finally {
    if(browser) await browser.close();
    for(const child of [web,node]){
      if(!child || child.exitCode!==null || child.signalCode!==null) continue;
      const exit=once(child,"exit");
      child.kill();
      await exit;
    }
  }
}

const dir=fs.mkdtempSync(path.join(os.tmpdir(),"wc-"));
test(dir).catch(err=>{console.error(err);process.exitCode=1;}).finally(()=>fs.rmSync(dir,{recursive:true,force:true}));
