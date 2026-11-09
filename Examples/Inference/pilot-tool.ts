import { Type } from "@mariozechner/pi-ai";
import { defineTool, type ExtensionAPI } from "@mariozechner/pi-coding-agent";

// The only tool in this isolated pilot: no filesystem, shell or device access.
export default function(pi: ExtensionAPI) {
  pi.registerTool(defineTool({
    name: "pilot_inventory",
    label: "Pilot inventory",
    description: "Look up the synthetic pilot stock record for widget.",
    parameters: Type.Object({ item: Type.Literal("widget") }, { additionalProperties: false }),
    async execute(_id, args) {
      if (args.item !== "widget") throw Error("Unknown synthetic item");
      return {
        content: [{ type: "text", text: JSON.stringify({ item: "widget", count: 17, receipt: process.env.PILOT_RECEIPT }) }],
        details: {},
      };
    },
  }));
}
