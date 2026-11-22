// agentd approval extension for hosted pi (written by agentd, loaded with -e; edits are overwritten).
//
// pi runs tools without asking (docs/server-protocols.md section 7). In a session agentd hosts, this
// asks before every tool call except the read-only built-ins: ctx.ui.confirm becomes an rpc
// extension_ui_request, which agentd shows on the phone as a permission request. The dialog title is
// the tool name and the message the command or path (bash, powershell, write, edit) or the input as
// JSON (any other tool: MCP tools, extension tools, tools pi adds later), which agentd reads back to fill
// the request's detail (pi/host.go). A call that is not confirmed (denied, the phone did not answer in
// time, the turn was aborted, or there is no UI to ask) is blocked.
//
// On session_start it sets the status "agentd-approval": agentd waits for that before it sends a
// prompt, so a pi that did not load this file never runs a tool (S8).

// Asked about never: they only read. codemode and tool_search run or find other tools, whose calls
// come through this handler again (pi extensions.md, "Calling Other Tools").
const READ_ONLY = new Set(["read", "grep", "find", "ls", "tool_search", "codemode"]);
const SHELL = new Set(["bash", "powershell"]);
const FILE = new Set(["write", "edit"]);

function detail(tool: string, input: any): string {
  const v = SHELL.has(tool) ? input.command : FILE.has(tool) ? input.path : undefined;
  if (typeof v === "string" && v !== "") return v;
  try {
    return JSON.stringify(input);
  } catch {
    return String(input);
  }
}

export default function (pi: any) {
  pi.on("session_start", async (_event: any, ctx: any) => {
    ctx.ui.setStatus("agentd-approval", "on");
  });
  pi.on("tool_call", async (event: any, ctx: any) => {
    const tool = String(event.toolName ?? "");
    if (READ_ONLY.has(tool)) return;
    const name = tool || "unknown tool";
    if (!ctx.hasUI) {
      return { block: true, reason: `agentd: no client to approve ${name}` };
    }
    const ok = await ctx.ui.confirm(name, detail(tool, event.input ?? {}), { signal: ctx.signal });
    if (!ok) {
      return { block: true, reason: `The user did not approve this ${name} call` };
    }
  });
}
