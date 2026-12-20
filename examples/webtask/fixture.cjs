"use strict";

// No provider traffic: the two independent browsers in the demo share only
// the fake provider's files. All interactions still go through visible UI.
const fs = require("node:fs");
const path = require("node:path");
const crypto = require("node:crypto");

async function install(context, dir, identity) {
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  await context.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== "https://gemini.google.com") return route.abort();
    const res = (data) => route.fulfill({ json: data });
    if (url.pathname === "/fixture/start") {
      const id = crypto.randomBytes(10).toString("hex");
      const prompt = route.request().postDataJSON().prompt;
      fs.writeFileSync(
        path.join(dir, id + ".json"),
        JSON.stringify({ id, prompt, at: Date.now(), identity }),
        { mode: 0o600, flag: "wx" },
      );
      return res({ id });
    }
    const match = url.pathname.match(/^\/fixture\/([a-f0-9]{20})(?:\/(allow|deny))?$/);
    if (match) {
      const base = path.join(dir, match[1]);
      const row = JSON.parse(fs.readFileSync(base + ".json", "utf8"));
      if (row.identity !== identity) return route.fulfill({ status: 403 });
      if (match[2]) {
        try {
          fs.writeFileSync(base + ".choice", JSON.stringify({ choice: match[2], at: Date.now() }), {
            mode: 0o600,
            flag: "wx",
          });
        } catch (e) {
          if (e.code !== "EEXIST") throw e;
        }
      }
      const choice = fs.existsSync(base + ".choice") ? JSON.parse(fs.readFileSync(base + ".choice")) : null;
      return res({ ...row, choice });
    }
    if (!/^\/app(?:\/[a-f0-9]{20})?$/.test(url.pathname)) return route.abort();
    return route.fulfill({
      contentType: "text/html; charset=utf-8",
      body: `<!doctype html>
      <style>body{font:16px sans-serif;margin:32px}user-query,model-response,message-content,remy-confirmation-card-v2,tool-call-card,.ql-editor{display:block;white-space:pre-wrap;padding:10px} .ql-editor{border:1px solid gray}button{padding:10px}</style>
      <h2>Web 任务 · 本机离线演示</h2><p>此窗口只显示模拟任务，不要填写账号或私人信息。</p><button aria-label="Google Account" data-account-id="${identity}">Demo</button>
      <button id="task" aria-pressed="false" onclick="this.setAttribute('aria-pressed','true')">任务</button>
      <main></main><div class="ql-editor" contenteditable="true"></div><button class="send-button">发送</button>
      <script>
      const main=document.querySelector('main');
      let id=location.pathname.split('/')[2], phase="";
      document.querySelector('.send-button').onclick=async function(){
        if(id||document.querySelector('#task').getAttribute('aria-pressed')!=='true')return;
        this.disabled=true;
        const prompt=document.querySelector('.ql-editor').innerText;
        const r=await fetch('/fixture/start',{method:"POST",body:JSON.stringify({prompt})});
        id=(await r.json()).id; history.replaceState({},'','/app/'+id);
        await refresh();
      };
      async function refresh(){
        if(!id)return;
        const r=await fetch('/fixture/'+id);
        if(!r.ok)return;
        const row=await r.json(), choice=row.choice;
        const next=!choice?"waiting":Date.now()-choice.at<2000?"running":"done";
        if(next===phase)return;
        phase=next;
        main.innerHTML='<user-query data-message-id="q"></user-query><model-response data-message-id="a"></model-response>';
        main.firstElementChild.textContent=row.prompt;
        const answer=main.lastElementChild;
        if(next==="waiting"){
          const sensitive=row.prompt.endsWith("[manual]");
          answer.innerHTML='<div data-task-step="1">准备样例报告</div><tool-call-card data-call-id="read">只读查询</tool-call-card><remy-confirmation-card-v2 data-card-id="sample"><p class="permission-summary"></p><button data-testid="confirmation-primary-button-0">允许一次</button><button data-testid="confirmation-secondary-button-0">拒绝</button></remy-confirmation-card-v2>';
          answer.querySelector("p").textContent=sensitive?"需要本人确认的测试操作":"读取公开样例图例";
          answer.querySelectorAll("button").forEach((b,i)=>b.onclick=async()=>{b.disabled=true;await fetch('/fixture/'+id+'/'+(i?'deny':'allow'),{method:'POST'});await refresh()});
        }else if(next==="running"){
          answer.innerHTML='<div data-task-step="2">核对结果</div><div data-task-step="flash">短暂可见的步骤</div><button class="stop-button">停止</button><message-content>未完成</message-content>';
          setTimeout(()=>answer.querySelector('[data-task-step="flash"]')?.remove(),120);
        }else{
          answer.innerHTML='<div data-artifact-id="demo">样例报告</div><message-content></message-content><button data-test-id="thumb-up">反馈</button>';
          answer.querySelector("message-content").textContent=choice.choice==="allow"?"已完成，回执 SKY-47":"已拒绝，未执行";
        }
      }
      refresh();setInterval(refresh,200);
      </script>`,
    });
  });
}
module.exports = { install };
