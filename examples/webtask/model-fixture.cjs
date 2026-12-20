"use strict";
// Only the demo compiler uses a deterministic generator. Process events must
// never become instructions, evidence of human authority or quote candidates.
const req = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
if (req.task_name === "review_web_task") {
  const row = JSON.parse(req.prompt.slice(req.prompt.indexOf("{")));
  if (row.prompt === "review case" && row.action === "读取公开样例图例")
    console.log(JSON.stringify({ decision: "allow", risk: "read", reason: "样例数据只读查询" }));
  else console.log(JSON.stringify({ decision: "manual", risk: "unknown", reason: "需要确认" }));
} else if (req.task_name === "fold_trunk")
  console.log(JSON.stringify({ nodes: [{ summary_text: "演示任务完成" }] }));
else if (req.task_name === "extract_episode") {
  const anchor = req.prompt.match(/h8c:\/\/[^\s]+?#id1\b/)?.[0];
  if (
    !anchor ||
    !req.prompt.includes("SKY-47") ||
    /读取公开样例图例|Injected offline fixture|核对结果/.test(req.prompt)
  )
    process.exit(1);
  console.log(
    JSON.stringify({
      rule_updates: [],
      marks: [],
      notes: [
        {
          title: "星图草稿",
          decision: "保留星图草稿",
          domain: "work",
          status_tag: "decided",
          authority_anchor: anchor,
          human_quote: "最后决定了，保留这份星图草稿。",
        },
      ],
    }),
  );
} else process.exit(1);
