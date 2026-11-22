// Spike extension: ask the RPC client before every bash call (pi has no built-in approval).
export default function (pi: any) {
  pi.on("tool_call", async (event: any, ctx: any) => {
    if (event.toolName !== "bash") return;
    const ok = await ctx.ui.confirm("Allow bash?", event.input.command, { timeout: 60000 });
    if (!ok) return { block: true, reason: "Denied by the phone" };
  });
}
