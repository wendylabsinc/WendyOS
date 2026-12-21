/* Bridge supplies its account ID to isolate sessions on the same origin. */
self.wendyBridgeAccount = new URL(self.location.href).searchParams.get("account");
if (!self.wendyBridgeAccount) throw new Error("Missing Bridge account");
importScripts("wendy-worker.js");
