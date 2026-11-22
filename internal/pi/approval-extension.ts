// agentd approval extension for hosted pi (written by agentd, loaded with -e; edits are overwritten).
//
// pi runs tools without asking (docs/server-protocols.md section 7). In a session agentd hosts, this
// asks before every call that runs a command or changes a file: ctx.ui.confirm becomes an rpc
// extension_ui_request, which agentd shows on the phone as a permission request. The dialog title is
// the tool name and the message the command or path, which agentd reads back to fill the request's
// detail (pi/host.go). A call that is not confirmed (denied, the phone did not answer in time, the turn
// was aborted, or there is no UI to ask) is blocked.

const GATED = new Set(["bash", "powershell", "write", "edit"]);

export default function (pi: any) {
  pi.on("tool_call", async (event: any, ctx: any) => {
    if (!GATED.has(event.toolName)) return;
    const input = event.input ?? {};
    const shell = event.toolName === "bash" || event.toolName === "powershell";
    const detail = String((shell ? input.command : input.path) ?? "");
    if (!ctx.hasUI) {
      return { block: true, reason: `agentd: no client to approve ${event.toolName}` };
    }
    const ok = await ctx.ui.confirm(event.toolName, detail, { signal: ctx.signal });
    if (!ok) {
      return { block: true, reason: `The user did not approve this ${event.toolName} call` };
    }
  });
}
