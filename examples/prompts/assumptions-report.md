Write a two-line report on how the search API behaves into
assumptions-demo/report.txt.

End your reply with one JSON object on the last line:
{"verdict": "pass" | "fail" | "human", "reason": "...", "assumptions": [...]}
In "assumptions", list every decision you took that this task does not
state and that affects observable behaviour or a contract, each as
{"decision": "...", "reason": "...", "impact": "..."}; naming and the
internal structure of the code are not assumptions. Write [] if there is
none. If this text is followed by a block of operator decisions for this
task, keep to them: an accepted assumption stands, a rejected one is
replaced by the operator's answer.
