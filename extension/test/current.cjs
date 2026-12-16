"use strict";

const assert = require("node:assert/strict");
const {setTimeout: wait} = require("node:timers/promises");

// Current composer controls intentionally have no localized send label.
// The host records Enter presses it receives instead of sending on selection.
function composer(claude, emptyProfile = false) {
  return `<!doctype html><meta charset="utf-8">
    <style>form{position:fixed;top:50%;left:10%;width:80%}[contenteditable]{white-space:pre-wrap;min-height:60px}</style>
    ${emptyProfile ? "<nav></nav>" : claude ? '<button data-testid="user-menu-button">Projects</button><button data-testid="model-selector-dropdown">Studio</button>' :
      '<button aria-label="打开个人资料菜单" data-user-id="app-shell"></button><button data-composer-model-picker><span data-model-selection-label>Canvas</span></button>'}
    <main></main>
    <form ${claude ? "" : "data-chatgpt-composer"}>
      <div class="ProseMirror" role="textbox" contenteditable="true" ${claude ? "" : "data-composer-input"}></div>
      <button type="submit" ${claude ? 'data-testid="chat-input-send"' : ""}>↑</button>
    </form>
    <script>
      window.sent = [];
      window.keys = [];
      document.onkeydown = e => {
        if (e.key === "Enter") {
          e.preventDefault();
          keys.push(e.repeat ? "repeat" : e.ctrlKey ? "ctrl" : e.metaKey ? "meta" : "enter");
        }
      };
      document.querySelector("form").onsubmit = e => {
        e.preventDefault();
        const editor = document.querySelector("[contenteditable]");
        sent.push(editor.innerText);
        editor.replaceChildren();
      };
    </script>`;
}

async function checkEnter(page, editor) {
  // Replace the SSR node and start composing before the observer's first scan.
  await editor.evaluate(el => {
    const live = el.cloneNode();
    el.replaceWith(live);
    live.textContent = "@Git";
    live.focus();
    live.dispatchEvent(new CompositionEvent("compositionstart", {bubbles:true}));
  });
  await page.keyboard.press("Enter");
  await wait(180);
  await page.keyboard.press("Enter");
  await editor.dispatchEvent("compositionend");
  await page.keyboard.press("Enter");
  await wait(100);
  await page.keyboard.press("Control+Enter");
  await page.keyboard.press("Meta+Enter");
  await editor.evaluate(el => el.setAttribute("aria-activedescendant", "option"));
  await page.keyboard.down("Enter");
  await editor.evaluate(el => el.removeAttribute("aria-activedescendant"));
  await page.keyboard.down("Enter");
  await page.keyboard.up("Enter");
  for (const attr of ['role="listbox"', 'role="menu" data-state="open"', 'class="ql-mention-list-container"', 'data-tippy-root']) {
    await page.locator("main").evaluate((el, attr) => { el.innerHTML = '<div '+attr+'>option</div>'; }, attr);
    await page.keyboard.press("Enter");
  }
  await page.locator("main").evaluate(el => { el.firstChild.style.visibility = "hidden"; });
  assert.deepEqual(await page.evaluate(() => keys),
    ["enter","enter","enter","ctrl","meta","enter","repeat","enter","enter","enter","enter"]);
  assert.deepEqual(await page.evaluate(() => sent), []);
  assert.equal(await editor.innerText(), "@Git");
}

async function checkTheme(page, editor) {
  for (const [light, dark] of [
    ["oklch(95% .01 260)", "oklch(.15 .01 260)"],
    ["color(srgb .95 .95 .95)", "color(srgb .1 .1 .1)"],
    ["color(display-p3 .95 .95 .95)", "color(display-p3 .1 .1 .1)"],
  ]) {
    for (const color of [light, dark]) {
      await editor.evaluate((el, ink) => {
        el.style.color = ink;
        window.dispatchEvent(new Event("resize"));
      }, color);
      const theme = await page.locator("#h8s-capsule").evaluate(el =>
        ["--scheme","--bg"].map(key => el.style.getPropertyValue(key)));
      assert.deepEqual(theme, color === light ? ["dark","#242424"] : ["light","#fff"], color);
    }
  }
}

async function checkFastSend(page, until, shadow, state) {
  const editor = page.locator("[contenteditable]");
  const start = async draft => {
    await page.goto("https://chatgpt.com/?profiles");
    await until(async () => (await shadow(page))?.includes("等待账号"), "initial profile");
    await editor.fill(draft);
  };
  const profile = name => page.locator("nav").evaluate((nav, name) => {
    const button = document.createElement("button");
    button.dataset.testid = "profile-button";
    button.textContent = name;
    nav.replaceChildren(button);
  }, name);
  const submitted = async () => {
    await page.waitForFunction(() => sent.length === 1,null,{timeout:1600});
    return page.evaluate(() => sent);
  };
  await start("Early click");
  await page.click("button[type=submit]");
  assert.deepEqual(await page.evaluate(() => sent), []);
  await profile("Later Studio");
  assert.match((await submitted())[0], /^<spine_context [\s\S]*<\/spine_context>\n\nEarly click$/);

  // Hold the real extension's account lookup until two trusted Enter events
  // have reached the composer. Only one submission may resume.
  await start("Early key");
  const worker = page.context().serviceWorkers()[0];
  const gate = await worker.evaluateHandle(() => {
    const fetch = self.fetch;
    let release;
    self.fetch = async (url, opts) => {
      if (url.endsWith("/accounts") && JSON.parse(opts.body).label === "Delayed Studio") {
        await new Promise(resolve => { release = resolve; });
      }
      return fetch(url, opts);
    };
    return {get pending() { return !!release; }, finish() { self.fetch = fetch; release?.(); }};
  });
  try {
    await profile("Delayed Studio");
    await until(() => gate.evaluate(g => g.pending), "in-flight account lookup");
    await editor.press("Enter");
    await editor.press("Enter");
    assert.deepEqual(await page.evaluate(() => [keys, sent]), [[],[]]);
  } finally {
    await gate.evaluate(g => g.finish());
    await gate.dispose();
  }
  assert.match((await submitted())[0], /^<spine_context [\s\S]*<\/spine_context>\n\nEarly key$/);

  await start("Old draft");
  await page.click("button[type=submit]");
  await editor.fill("Changed draft");
  await profile("Later Studio");
  await until(async () => (await shadow(page))?.includes("general"), "edited while waiting");
  assert.deepEqual(await page.evaluate(() => sent), []);
  assert.equal(await editor.innerText(), "Changed draft");

  await start("Previous page");
  await page.click("button[type=submit]");
  await page.evaluate(() => history.pushState({}, "", "/?temporary-chat=true"));
  await profile("Later Studio");
  await until(async () => (await shadow(page))?.includes("general"), "new page route");
  assert.deepEqual(await page.evaluate(() => sent), []);
  assert.equal(await editor.innerText(), "Previous page");

  await start("No profile");
  await page.click("button[type=submit]");
  assert.deepEqual(await submitted(), ["No profile"]);
  await profile("Late Arrival");
  await until(async () => (await state()).accounts.some(a => a.label === "Late Arrival"), "late route");
  assert.deepEqual(await page.evaluate(() => sent), ["No profile"]);
  console.log("Fast click, delayed route, repeated Enter, edited draft, navigation and timeout OK");
}

async function checkProfiles(page, state, until, shadow, checkFold, rows) {
  const waitForLabel = label => until(async () => (await shadow(page))?.includes(label), label);
  for (const claude of [false, true]) {
    const before = (await state()).accounts.length;
    const name = claude ? "Paper Studio" : "Canvas Studio";
    await page.goto(claude ? "https://claude.ai/new?profiles" : "https://chatgpt.com/?profiles");
    await waitForLabel("等待账号");
    await page.locator("nav").evaluate((nav, claude) => {
      nav.innerHTML = claude
        ? '<button data-look="account" aria-haspopup="menu"><i></i><span></span><small>\ue027</small></button>'
        : '<button aria-label="打开个人资料菜单" aria-busy="true" hidden>正在加载个人资料D</button>';
    }, claude);
    await wait(300);
    assert.equal((await state()).accounts.length,before,"loading placeholders must not be discovered");
    await page.locator("nav").evaluate((nav, {claude, name}) => {
      if (claude) {
        nav.querySelector("span").textContent = name;
      } else {
        nav.insertAdjacentHTML("beforeend", '<button aria-label="打开个人资料菜单"></button>' +
          '<div class="pointer-events-none relative"><span></span><div>Plus</div></div>');
        nav.querySelector("span").textContent = name;
      }
    }, {claude, name});
    await waitForLabel("general");
    await page.locator("nav").evaluate((nav, claude) => {
      if (claude) nav.querySelector("small").textContent = "·Pro\ue027";
      else nav.querySelector("[hidden]").textContent = "正在加载个人资料";
    }, claude);
    await wait(300);
    const accounts = (await state()).accounts;
    assert.equal(accounts.length, before+1);
    assert.ok(accounts.some(a => a.label === name));
    assert.ok(!accounts.some(a => a.account_key.endsWith(":default")));
    assert.equal((await shadow(page,"$state")).skip,true);
    if (!claude) {
      // Exercise an optimistic prompt and a replacement with an accepted ID.
      const editor = page.locator("[contenteditable]");
      await editor.evaluate(el => {
        el.removeAttribute("data-composer-input");
        el.setAttribute("data-composer-markdown", "");
        const p = document.createElement("p");
        p.textContent = "First prompt";
        el.append(p);
        el.focus();
      });
      await editor.press("Enter");
      await page.waitForFunction(() => sent.length === 1);
      const full = await page.evaluate(() => sent[0]);
      assert.match(full,/^<spine_context [\s\S]*<\/spine_context>\n\nFirst prompt$/);
      const xml = full.split("\n\nFirst prompt")[0];
      const draw = async accepted => {
        const firstPaint = await page.evaluate(accepted => {
          const main = document.querySelector("main");
          const bubble = document.createElement("div");
          bubble.dataset.userMessageBubble = "true";
          bubble.style.overflow = "hidden";
          const body = document.createElement("div");
          body.className = "text-size-chat whitespace-pre-wrap";
          body.style.whiteSpace = accepted ? "pre-wrap" : "normal";
          const code = document.createElement("code");
          const cut = sent[0].indexOf("Local test opening");
          code.textContent = sent[0].slice(cut,cut+5);
          body.append(sent[0].slice(0,cut),code,sent[0].slice(cut+5));
          bubble.append(body);
          const turn = document.createElement("div");
          if (accepted) {
            turn.dataset.acceptedPromptId = "accepted";
            turn.dataset.chatgptSearchUnitKey = "sample:0:user";
          } else {
            history.pushState({},"","/c/hydrated");
          }
          turn.append(bubble);
          main.replaceChildren(turn);
          return new Promise(resolve => requestAnimationFrame(() =>
            resolve({raw:code.getClientRects().length, height:body.getBoundingClientRect().height})));
        }, accepted);
        assert.equal(firstPaint.raw,0,"raw inline XML visible on first paint");
        assert.ok(firstPaint.height>30 && firstPaint.height<100,"pill and prompt should both be visible");
        await checkFold(xml,"First prompt");
      };
      await draw(false);
      await wait(2000);
      assert.equal(rows("hydrated").length,0,"provisional turn archived before acceptance");
      // The accepted wrapper can also reuse the existing bubble. Updating
      // its children must not restore a second, stale projection.
      await page.locator("main > div").evaluate(turn => {
        turn.dataset.acceptedPromptId = "accepted";
        turn.dataset.chatgptSearchUnitKey = "sample:0:user";
      });
      await wait(250);
      await page.locator("main .whitespace-pre-wrap").evaluate(el => el.append(document.createElement("span")));
      await checkFold(xml,"First prompt");
      await draw(true);
      await until(() => rows("hydrated").length === 1,"accepted prompt archive");
      assert.deepEqual(rows("hydrated").map(m=>[m.text,m.turn_key]),[[full,"user:accepted"]]);
      console.log("ChatGPT profile, optimistic prompt, inline code and accepted replacement OK");
    }
  }

  // Even when a provider never supplies an identity, a manual alias can be
  // selected and cleared without discovering the provisional default key.
  await page.goto("https://chatgpt.com/?profiles");
  await waitForLabel("等待账号");
  await shadow(page,"chip");
  assert.match((await shadow(page,"$state")).summary, /账号.*侧栏.*别名/);
  await shadow(page,"账号别名");
  await page.keyboard.insertText("Studio Alias");
  await shadow(page,"切换");
  await waitForLabel("general");
  assert.ok((await state()).accounts.some(a => a.label === "Studio Alias" && a.account_key.includes(":alias:")));
  await shadow(page,"自动识别");
  await waitForLabel("等待账号");
  assert.ok(!(await state()).accounts.some(a => a.account_key.endsWith(":default")));
  console.log("Hydrating profiles, overlay captions, plan changes and manual fallback alias OK");
}

module.exports = async function currentSites({ctx, archive, state, until, shadow, bubbleNodes}) {
  const page = await ctx.newPage();
  const xml = '<spine_context profile="craft">\n  </spine_context> 示例\n旧方案\n</spine_context>';
  async function checkFold(expected, question) {
    const client = await ctx.newCDPSession(page);
    try {
      const [button, pre, body, slot] = await bubbleNodes(client);
      assert.equal(button.attributes.includes("hidden"), false);
      assert.ok(pre.attributes.includes("hidden") && slot.attributes.includes("hidden"));
      assert.equal(pre.children[0].nodeValue, expected);
      if (question) assert.equal(body.children[0].nodeValue, question);
      else assert.ok(body.attributes.includes("hidden"));
      const {model:{border}} = await client.send("DOM.getBoxModel", {nodeId:button.nodeId});
      assert.ok(border[2]-border[0]>100 && border[5]-border[1]>20,"visible pill");
    } finally {
      await client.detach();
    }
  }
  const rows = id => archive().filter(m => m.conversation_id === id);
  await page.route("https://**/*", route => {
    const host = new URL(route.request().url()).hostname;
    return route.fulfill({contentType:"text/html", body:host === "gemini.google.com" ?
      '<!doctype html><meta charset="utf-8"><button data-test-id="bard-mode-menu-button">Reason</button><main></main>' :
      composer(host === "claude.ai", route.request().url().endsWith("?profiles"))});
  });
  await checkFastSend(page,until,shadow,state);
  await checkProfiles(page,state,until,shadow,checkFold,rows);
  for (const url of ["https://claude.ai/new?incognito=true", "https://chatgpt.com/?temporary-chat=true"]) {
    const claude = url.includes("claude.ai");
    await page.goto(url);
    await until(async () => (await shadow(page))?.includes("general"), url + " capsule");
    const editor = page.locator("[contenteditable]");
    if (claude) {
      // The uncolored form falls back to a solid surface. Neither the tab
      // nor the privacy banner should capture the pointer while reading.
      await page.mouse.move(2, 2);
      await page.waitForSelector("#h8s-capsule", {state:"hidden"});
      await editor.focus();
      await page.waitForSelector("#h8s-capsule.active");
      assert.equal(await page.locator("#h8s-capsule").evaluate(el => el.style.getPropertyValue("--bg")), "#fff");
      await checkTheme(page, editor);
    }
    if (!claude) {
      const account = (await state()).accounts.find(a => a.provider === "chatgpt" && !a.label);
      assert.ok(account && account.account_key !== "chatgpt:default");
      await page.locator("[data-user-id]").evaluate(el => { el.textContent = "Canvas Lab"; });
      await until(async () => (await state()).accounts.some(a =>
        a.account_key === account.account_key && a.label === "Canvas Lab"), "late profile label");
      await checkEnter(page, editor);
    }
    await editor.fill("temporary");
    await editor.press("Enter");
    await page.waitForFunction(() => sent.length === 1);
    // Both routes can stay on the composer URL without a canonical thread.
    // Let the extension assign a temporary ID before each navigation.
    const temporaryRows = () => archive().filter(m => m.conversation_id.startsWith("temporary-"));
    if (!claude) {
      await page.locator("main").evaluate(el => {
        el.innerHTML = '<div data-accepted-prompt-id="temporary">temporary</div>';
      });
      await until(() => temporaryRows().length === 1, "temporary thread", 14000);
    }
    await page.evaluate(() => {
      document.querySelector("main").replaceChildren();
      history.pushState({}, "", location.pathname);
      dispatchEvent(new PopStateEvent("popstate"));
    });
    await wait(200);
    await editor.fill("normal");
    await page.click('button[type="submit"]');
    await page.waitForFunction(() => sent.length === 2);
    const sent = await page.evaluate(() => window.sent);
    assert.match(sent[0], /^<spine_context [\s\S]*<\/spine_context>\n\ntemporary$/);
    assert.match(sent[1], /^<spine_context [\s\S]*<\/spine_context>\n\nnormal$/);
    if (claude) {
      const code = "  const x = 1;\n  print(x);";
      for (const split of [false,true]) {
        const id = split ? "split" : "current";
        const opening = split ? xml.replace("示例\n", "示例\n\n") : xml;
        const prefix = opening + "\n\n\n\n前文";
        await page.evaluate(({id, split, prefix, code}) => {
          history.pushState({}, "", "/chat/" + id);
          const main = document.querySelector("main");
          main.innerHTML = `<div data-testid="user-message" data-message-id="msg">
            <p class="whitespace-pre-wrap" style="white-space:pre-wrap"></p>
            <pre><code></code></pre>
            <button><img width="24" height="24" alt="attachment"></button><p class="whitespace-pre-wrap">后文</p></div>`;
          const first = main.querySelector("p");
          first.textContent = prefix;
          if (split) {
            main.querySelector("code").className = "whitespace-pre-wrap";
            const second = first.cloneNode();
            second.style.whiteSpace = "normal";
            const cut = prefix.indexOf("\n\n");
            first.textContent = prefix.slice(0, cut);
            second.textContent = prefix.slice(cut + 2);
            first.after(second);
          }
          main.querySelector("code").textContent = code;
        }, {id, split, prefix, code});
        await until(() => rows(id).length === 1, "Claude archive " + id);
        assert.equal(rows(id)[0].model, "Studio");
        assert.equal(rows(id)[0].text, [prefix,code,"后文"].join("\n\n"));
        await checkFold(opening, "前文");
        for (const selector of ["pre code", "button img", "p:last-child"]) {
          assert.ok(await page.locator("main " + selector).isVisible(), selector);
        }
      }
      const chunks = ['<spine_context profile="craft">\nContext', "Two", "Three", "Four", "Five", "Six", "End\n</spine_context>","Question"];
      const grid = await page.evaluate(lines => {
        history.pushState({}, "", "/chat/grid");
        const message = document.createElement("div");
        message.dataset.testid = "user-message";
        message.style.cssText = "display:grid;row-gap:8px";
        for (const value of lines) {
          const p = document.createElement("p");
          p.className = "whitespace-pre-wrap";
          p.style.margin = "0";
          value.split("\n").forEach((line,i) => {
            if (i) p.append(document.createElement("br"));
            p.append(line);
          });
          message.append(p);
        }
        document.querySelector("main").replaceChildren(message);
        return new Promise(resolve => requestAnimationFrame(() => {
          const parts = Array.from(message.children);
          resolve({gap:parts.at(-1).getBoundingClientRect().top-parts[0].getBoundingClientRect().bottom,
            middle:parts.slice(1,-1).map(p=>getComputedStyle(p).display)});
        }));
      },chunks);
      assert.equal(grid.gap,8,"only a single native grid gap should remain");
      assert.deepEqual(grid.middle, Array(6).fill("none"));
      await checkFold(chunks.slice(0,-1).join("\n\n"),"");
      await until(() => rows("grid").length===1,"grid archive");
      assert.equal(rows("grid")[0].text,chunks.join("\n\n"));
      await page.locator("main p").first().evaluate(p=>p.textContent="edited");
      await page.waitForFunction(()=>Array.from(document.querySelectorAll("main p")).every(p=>p.getBoundingClientRect().height>0));
      console.log("Claude grid gap, raw transcript and host restoration OK");
      console.log("CSS Color 4 themes, Claude code, attachments and split openings OK");
    } else {
      await page.locator("main").evaluate(el => {
        el.innerHTML = '<div data-accepted-prompt-id="normal">normal</div>';
      });
      await until(() => temporaryRows().length === 2, "second temporary thread", 14000);
      assert.notEqual(temporaryRows()[0].conversation_id, temporaryRows()[1].conversation_id);
    }
  }
  console.log("Hydration, IME commit, modified/repeated Enter, menus, temporary routes and current send buttons OK");

  await page.evaluate(() => {
    history.pushState({}, "", "/c/shell");
    document.querySelector("main").innerHTML = `
      <article data-turn-key="outer" data-virtualized-turn>
        <div data-accepted-prompt-id="00000000-0000-4000-8000-000000000001" data-chatgpt-search-unit-key="outer:12:user">
          <h4 data-conversation-role="user">You said</h4>
          <div data-user-message-bubble="true"><div class="whitespace-pre-wrap">question</div><button>edit</button></div>
        </div>
        <div data-chatgpt-assistant-response data-talvt-turn-state="streaming" data-chatgpt-search-unit-key="outer:12:assistant">
          <div data-response-body="00000000-0000-4000-8000-000000000002">answer</div><button>copy</button>
        </div>
      </article>`;
  });
  await wait(2000);
  assert.equal(rows("shell").length, 0);
  await page.locator("[data-talvt-turn-state]").evaluate(el => el.dataset.talvtTurnState = "complete");
  await until(() => rows("shell").length === 2, "ChatGPT shell settled", 3500);
  assert.deepEqual(rows("shell").map(m => [m.turn_key,m.seq,m.text,m.model]), [
    ["user:00000000-0000-4000-8000-000000000001",24,"question","Canvas"],
    ["assistant:00000000-0000-4000-8000-000000000002",25,"answer","Canvas"],
  ]);
  await page.locator("main").evaluate(el => {
    el.innerHTML = '<article data-turn-key="earlier" data-chatgpt-search-unit-key="earlier:4:assistant"><div data-chatgpt-assistant-response><div data-dil-message-id="early">earlier</div></div></article>';
  });
  await until(() => rows("shell").length === 3, "ChatGPT earlier window");
  assert.deepEqual(rows("shell").map(m => [m.id,m.seq]), [[1,24],[2,25],[3,9]]);
  assert.equal(rows("shell")[2].turn_key, "assistant:early");
  console.log("App shell message IDs, body selection, streaming and global order OK");

  await page.goto("https://gemini.google.com/u/2/app/offscreen");
  await page.locator("main").evaluate(el => {
    el.innerHTML = `
      <div style="height:20000px"></div>
      <div class="conversation-container" id="pair" style="content-visibility:auto;contain-intrinsic-size:100px">
        <user-query><div data-turn-id="prompt"><div class="query-content" id="user-query-content-7">question</div></div></user-query>
        <model-response><structured-content-container class="model-response-text has-thoughts">
          <button>thoughts</button><message-content id="reply">answer</message-content>
        </structured-content-container></model-response>
      </div>`;
  });
  await until(() => rows("offscreen").length === 2, "Gemini skipped layout");
  assert.deepEqual(rows("offscreen").map(m => [m.turn_key,m.seq,m.text,m.model]), [
    ["user:prompt",14,"question","Reason"], ["assistant:reply",15,"answer","Reason"],
  ]);
  await page.locator("main").evaluate(el => {
    el.innerHTML = `<div class="conversation-container" id="image">
      <user-query><div class="query-content"><img alt=""></div></user-query>
      <model-response><div class="model-response-text">image reply</div></model-response></div>`;
  });
  await until(() => rows("offscreen").length === 3, "Gemini attachment window");
  await page.locator("main").evaluate(el => {
    el.insertAdjacentHTML("afterbegin", '<div class="conversation-container" id="middle"><user-query>more</user-query><model-response>between</model-response></div>');
  });
  await until(() => rows("offscreen").length === 5, "Gemini overlapping window");
  const history = rows("offscreen").sort((a,b) => a.seq - b.seq);
  assert.deepEqual(history.map(m => m.turn_key), ["user:prompt","assistant:reply","user:middle","assistant:middle","assistant:image"]);
  assert.equal(new Set(history.map(m => m.seq)).size, 5);
  console.log("Gemini off-screen text, thought controls, attachments and overlapping windows OK");
  await page.goto("https://gemini.google.com/u/2/app/paragraphs");
  await page.locator("main").evaluate((el, xml) => {
    const holder = document.createElement("div");
    holder.className = "conversation-container";
    holder.style.cssText = "content-visibility:auto;contain-intrinsic-size:100px";
    holder.innerHTML = `<user-query><div class="query-content">
      <span class="user-query-bubble-with-background" style="display:block" data-turn-id="visible">
        <div class="query-text collapsed" style="max-height:96px;overflow:hidden"><h5 class="cdk-visually-hidden screen-reader-user-query-label"></h5></div>
      </span><button>编辑提示</button></div></user-query>`;
    holder.querySelector("h5").textContent = "你说 " + xml.slice(0,36);
    for (const line of (xml + "\n\n提问").split("\n")) {
      const p = document.createElement("p");
      p.className = "query-text-line";
      const span = document.createElement("span");
      span.textContent = line;
      p.append(line ? span : document.createElement("br"));
      holder.querySelector(".query-text").append(p);
    }
    const spacer = document.createElement("div");
    spacer.style.height = "20000px";
    const skipped = holder.cloneNode(true);
    skipped.querySelector("span").dataset.turnId = "skipped";
    el.replaceChildren(holder, spacer, skipped);
  }, xml);
  await page.waitForFunction(() => {
    const [shown, skipped] = document.querySelectorAll(".query-text");
    return shown.textContent.includes("提问") && skipped.innerText === "";
  });
  await until(() => rows("paragraphs").length === 2, "Gemini paragraph archive");
  assert.deepEqual(rows("paragraphs").map(m => [m.turn_key,m.text]), [
    ["user:visible",xml + "\n\n提问"], ["user:skipped",xml + "\n\n提问"],
  ]);
  await checkFold(xml, "提问");
  const query = page.locator(".query-text").first();
  const client = await ctx.newCDPSession(page);
  try {
    const [button] = await bubbleNodes(client);
    const {model:{border}} = await client.send("DOM.getBoxModel",{nodeId:button.nodeId});
    await page.mouse.click(border[0]+10,border[1]+10);
    assert.ok((await query.boundingBox()).height > 96,"expanded opening is clipped by Gemini");
    assert.equal(rows("paragraphs")[0].text,xml+"\n\n提问");
    await page.mouse.click(border[0]+10,border[1]+10);
    assert.ok((await query.boundingBox()).height < 96);
  } finally {
    await client.detach();
  }
  for (const bubble of await page.locator(".user-query-bubble-with-background").all()) {
    await bubble.scrollIntoViewIfNeeded();
    assert.ok(await bubble.isVisible());
    assert.ok(await bubble.locator("..").locator("button").isVisible());
    assert.ok(!await bubble.locator("p").first().isVisible());
  }
  console.log("Gemini nested on-screen and skipped paragraphs preserve bubbles, controls and archive OK");
  await page.close();
};
