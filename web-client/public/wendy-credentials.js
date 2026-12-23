/* Origin-scoped credentials. This script runs only in the WASM worker. */
self.wendyCredentials = (() => {
  let opening;
  function open() {
    if (!opening)
      opening = new Promise((resolve, reject) => {
        const request = indexedDB.open("wendy-client", 1);
        request.onupgradeneeded = () =>
          request.result.createObjectStore("credentials");
        request.onsuccess = () => resolve(request.result);
        request.onerror = () => {
          opening = undefined;
          reject(request.error);
        };
        request.onblocked = () => {
          opening = undefined;
          reject(new Error("Browser storage is blocked"));
        };
      });
    return opening;
  }
  async function transaction(mode, operation) {
    const db = await open();
    return new Promise((resolve, reject) => {
      const tx = db.transaction("credentials", mode);
      const request = operation(tx.objectStore("credentials"));
      tx.oncomplete = () => resolve(request.result ?? "");
      tx.onerror = () => reject(tx.error);
      tx.onabort = () =>
        reject(tx.error || new Error("Credential storage was interrupted"));
    });
  }
  const get = (key) => transaction("readonly", (store) => store.get(key));
  // One sign-in per organization: records are keyed "<tenant>:<subject>", the
  // same pair the wrapped seed's aad carries. "current" names the slot the
  // last sign-in used, so a new worker restores it. "session" is the single
  // slot from before; the first load moves it to its organization's slot.
  const CURRENT = "current";
  const LEGACY = "session";
  let current;
  const slotOf = (aad) => {
    if (!aad.startsWith("operator-key:")) throw new Error("Invalid key label");
    return aad.slice("operator-key:".length);
  };
  const KEY_KINDS = ["registry", "approval"];
  // This browser's session keys (WDY-4375 "Also ruled": the machine's key
  // survives logout and login of the same account) live outside the sign-in
  // records, one entry per account: "keys:" + a label naming the auth issuer,
  // tenant and subject. Sign-out never touches them; nothing else reads them.
  const KEYS = "keys:";
  const keysOf = (label) => {
    if (typeof label !== "string" || !label.startsWith("session-key\n"))
      throw new Error("Invalid key label");
    return KEYS + label;
  };
  // registry: registryWrappingKey, registryIV, wrappedRegistryKey; likewise approval.
  const keyFields = (kind) => {
    if (!KEY_KINDS.includes(kind)) throw new Error("Invalid key kind");
    const Kind = kind[0].toUpperCase() + kind.slice(1);
    return { wrapping: kind + "WrappingKey", iv: kind + "IV", wrapped: "wrapped" + Kind + "Key" };
  };
  // The auth issuer a saved sign-in (record or session JSON) was made with.
  const issuerOf = (record) => {
    try {
      const issuer = JSON.parse(sessionOf(record))?.profile?.issuer;
      return typeof issuer === "string" ? issuer : "";
    } catch {
      return "";
    }
  };
  const sessionOf = (record) =>
    typeof record === "string" ? record : (record?.session ?? "");
  async function migrate() {
    const legacy = await get(LEGACY);
    if (legacy === "") return;
    let profile;
    try {
      profile = JSON.parse(sessionOf(legacy)).profile;
    } catch {}
    const slot =
      profile?.tenant && profile?.subject
        ? profile.tenant + ":" + profile.subject
        : "";
    await transaction("readwrite", (store) => {
      if (slot) {
        store.put(legacy, slot);
        store.put(slot, CURRENT);
      }
      return store.delete(LEGACY);
    });
  }
  async function currentSlot() {
    if (current) return current;
    await migrate();
    current = (await get(CURRENT)) || undefined;
    return current;
  }
  async function slots(tenant) {
    const keys = await transaction("readonly", (store) => store.getAllKeys());
    return keys.filter(
      (key) =>
        key !== CURRENT &&
        key !== LEGACY &&
        !key.startsWith(KEYS) &&
        (!tenant || key.startsWith(tenant + ":")),
    );
  }
  async function putSessionKey(label, key, kind) {
    keyFields(kind);
    const wrappingKey = await crypto.subtle.generateKey(
      { name: "AES-GCM", length: 256 },
      false,
      ["encrypt", "decrypt"],
    );
    const iv = crypto.getRandomValues(new Uint8Array(12));
    const wrapped = await crypto.subtle.encrypt(
      { name: "AES-GCM", iv, additionalData: new TextEncoder().encode(kind + "\n" + label) },
      wrappingKey,
      key,
    );
    const slot = keysOf(label);
    const entry = (await get(slot)) || {};
    await transaction("readwrite", (store) =>
      store.put({ ...entry, [kind]: { wrappingKey, iv, wrapped } }, slot),
    );
  }

  // A key an earlier worker kept in a sign-in record moves to the account's
  // key store before the record is removed or replaced by another account,
  // when the record names a complete identity: its profile's issuer, tenant
  // and subject, and the slot it is in. Otherwise it goes with the record.
  // Never blocks the removal: a key that cannot move is dropped.
  async function rescueRecordKeys(slot) {
    try {
      const record = await get(slot);
      if (typeof record !== "object" || !record) return;
      let profile;
      try {
        profile = JSON.parse(sessionOf(record))?.profile;
      } catch {
        return;
      }
      const { issuer, tenant, subject } = profile ?? {};
      const complete = [issuer, tenant, subject].every(
        (f) => typeof f === "string" && f !== "" && !f.includes("\n"),
      );
      if (!complete || slot !== tenant + ":" + subject) return;
      const label = "session-key\n" + issuer + "\n" + tenant + "\n" + subject;
      const aad = "operator-key:" + slot;
      for (const kind of KEY_KINDS) {
        const f = keyFields(kind);
        if (!record[f.wrapped] || (await get(keysOf(label)))?.[kind]) continue;
        const key = new Uint8Array(
          await crypto.subtle.decrypt(
            { name: "AES-GCM", iv: record[f.iv], additionalData: new TextEncoder().encode(kind + "-" + aad) },
            record[f.wrapping],
            record[f.wrapped],
          ),
        );
        try {
          await putSessionKey(label, key, kind);
        } finally {
          key.fill(0);
        }
      }
    } catch {}
  }

  // WDY-3920, as the console does: the operator key's ML-DSA seed is
  // AES-GCM-encrypted under a NON-extractable WebCrypto key stored next to it
  // as a CryptoKey. Page script cannot export that key, but script running in
  // this origin can still call decrypt, so this protects the seed at rest
  // (readable records, disk), not against XSS. aad is the tenant and operator.
  // A record that is a string comes from before this and holds the key in
  // plaintext; the worker rewraps it on its first restore.
  return {
    // The slot this worker uses, or undefined before the first load.
    slot: () => current,
    // Selects this worker's organization: subject picks one operator, tenant
    // alone the most recent sign-in to it. It reports whether one is saved.
    select: async (tenant, subject) => {
      await currentSlot();
      let slot = subject ? tenant + ":" + subject : "";
      if (!slot) {
        const saved = await slots(tenant);
        const last = await get(CURRENT);
        slot = saved.includes(last) ? last : (saved[0] ?? tenant + ":");
      }
      current = slot;
      if ((await get(slot)) === "") return false;
      await transaction("readwrite", (store) => store.put(slot, CURRENT));
      return true;
    },
    load: async () => {
      const slot = await currentSlot();
      return slot ? sessionOf(await get(slot)) : "";
    },
    loadKey: async (aad) => {
      const record = await get(slotOf(aad));
      if (typeof record?.session !== "string")
        throw new Error("No wrapped operator key");
      return new Uint8Array(
        await crypto.subtle.decrypt(
          {
            name: "AES-GCM",
            iv: record.iv,
            additionalData: new TextEncoder().encode(aad),
          },
          record.wrappingKey,
          record.wrappedSeed,
        ),
      );
    },
    saveWrapped: async (session, seed, aad) => {
      const slot = slotOf(aad);
      const wrappingKey = await crypto.subtle.generateKey(
        { name: "AES-GCM", length: 256 },
        false,
        ["encrypt", "decrypt"],
      );
      const iv = crypto.getRandomValues(new Uint8Array(12));
      const wrappedSeed = await crypto.subtle.encrypt(
        { name: "AES-GCM", iv, additionalData: new TextEncoder().encode(aad) },
        wrappingKey,
        seed,
      );
      // A token refresh of the same account (issuer, tenant and subject)
      // rewrites the record and keeps its LTE report state and any registry
      // or approval key not yet moved to the key store. Any other sign-in to
      // this slot starts without them.
      const previous = await get(slot);
      const kept = {};
      if (
        typeof previous === "object" && previous &&
        issuerOf(previous) !== "" &&
        issuerOf(previous) === issuerOf(session)
      ) {
        for (const kind of KEY_KINDS)
          for (const field of Object.values(keyFields(kind)))
            if (previous[field] !== undefined) kept[field] = previous[field];
        if (previous.lteKept !== undefined) kept.lteKept = previous.lteKept;
      } else await rescueRecordKeys(slot);
      await transaction("readwrite", (store) => {
        store.put({ session, wrappingKey, iv, wrappedSeed, ...kept }, slot);
        return store.put(slot, CURRENT);
      });
      current = slot;
    },
    // Before the per-account key store, the registry key was kept in the
    // sign-in record; the worker reads it once to move it (loadSessionKey).
    // Only for the account the record was signed in as: issuer included.
    loadRegistryKey: async (aad, kind, issuer) => {
      const f = keyFields(kind);
      const record = await get(slotOf(aad));
      if (!record?.[f.wrapped] || !issuer || issuerOf(record) !== issuer)
        return undefined;
      return new Uint8Array(
        await crypto.subtle.decrypt(
          {
            name: "AES-GCM",
            iv: record[f.iv],
            additionalData: new TextEncoder().encode(kind + "-" + aad),
          },
          record[f.wrapping],
          record[f.wrapped],
        ),
      );
    },
    // Removes a moved key from the sign-in record, once the key store holds it.
    dropRegistryKey: async (aad, kind) => {
      const f = keyFields(kind);
      const slot = slotOf(aad);
      // The worker holds the credentials lock across this read and write.
      const record = await get(slot);
      if (typeof record !== "object" || !record) return;
      const { [f.wrapping]: _w, [f.iv]: _i, [f.wrapped]: _k, ...rest } = record;
      await transaction("readwrite", (store) => store.put(rest, slot));
    },
    // The last LTE report shown per device and intent_id (WDY-4690), so a
    // replayed older report is refused after a reload. Per sign-in; goes with
    // sign-out. Values are JSON strings written by the worker.
    loadLteKept: async (aad, device) => {
      const record = await get(slotOf(aad));
      return record?.lteKept?.[device] ?? "";
    },
    saveLteKept: async (aad, device, value) => {
      const slot = slotOf(aad);
      const record = await get(slot);
      if (typeof record?.session !== "string")
        throw new Error("No saved sign-in for LTE reports");
      await transaction("readwrite", (store) =>
        store.put(
          { ...record, lteKept: { ...record.lteKept, [device]: value } },
          slot,
        ),
      );
    },
    // An account's session key of kind ("registry" or "approval"), wrapped
    // under its own non-extractable AES-GCM key with the label and kind as
    // additional data, so an entry copied to another account does not open.
    loadSessionKey: async (label, kind) => {
      keyFields(kind);
      const entry = (await get(keysOf(label)))?.[kind];
      if (!entry) return undefined;
      return new Uint8Array(
        await crypto.subtle.decrypt(
          { name: "AES-GCM", iv: entry.iv, additionalData: new TextEncoder().encode(kind + "\n" + label) },
          entry.wrappingKey,
          entry.wrapped,
        ),
      );
    },
    saveSessionKey: putSessionKey,
    clear: async () => {
      const slot = await currentSlot();
      if (!slot) return;
      await rescueRecordKeys(slot);
      await transaction("readwrite", (store) => store.delete(slot));
    },
    // Removes every saved sign-in to tenant, or every saved sign-in.
    forget: async (tenant) => {
      await currentSlot();
      const doomed = await slots(tenant);
      for (const slot of doomed) await rescueRecordKeys(slot);
      if (!tenant) doomed.push(CURRENT);
      if (doomed.length)
        await transaction("readwrite", (store) => {
          let request;
          for (const key of doomed) request = store.delete(key);
          return request;
        });
    },
  };
})();

/* Pending redirects use their own database: no credential schema upgrade,
   organization slot, token or signing key is involved. Only Go sees plaintext. */
self.wendyPending = (() => {
  const LIFETIME = 10 * 60 * 1000;
  const MAX_RECORDS = 32;
  const MAX_BYTES = 8192; // browserauth.MaxRedirectRecord
  const validHandle = (handle) => /^[A-Za-z0-9_-]{43}$/.test(handle);
  const live = (record, now) =>
    Number.isSafeInteger(record?.created) &&
    record.created <= now && now < record.created + LIFETIME;
  const aad = (handle, created) =>
    new TextEncoder().encode(`wendy-pending-v1:${handle}:${created}`);
  function open() {
    return new Promise((resolve, reject) => {
      let settled = false;
      const request = indexedDB.open("wendy-auth-pending", 1);
      const fail = (error) => {
        settled = true;
        clearTimeout(timer);
        reject(error);
      };
      const timer = setTimeout(() => fail(new Error("Pending sign-in storage timed out")), 5000);
      request.onupgradeneeded = () => {
        if (settled) { request.transaction.abort(); return; }
        request.result.createObjectStore("pending");
      };
      request.onsuccess = () => {
        clearTimeout(timer);
        const db = request.result;
        if (settled) { db.close(); return; }
        settled = true;
        db.onversionchange = () => db.close();
        resolve(db);
      };
      request.onerror = () => fail(request.error);
      request.onblocked = () => fail(new Error("Pending sign-in storage is blocked"));
    });
  }
  async function transact(operation) {
    const db = await open();
    try {
      return await new Promise((resolve, reject) => {
        const tx = db.transaction("pending", "readwrite");
        let result;
        let failure;
        tx.oncomplete = () => resolve(result);
        tx.onerror = tx.onabort = () => reject(failure || tx.error || new Error("Pending sign-in storage was interrupted"));
        const store = tx.objectStore("pending");
        const now = Date.now();
        const kept = [];
        const cursor = store.openCursor();
        cursor.onsuccess = () => {
          const item = cursor.result;
          if (item) {
            if (!live(item.value, now)) item.delete();
            else kept.push({ handle: item.primaryKey, created: item.value.created });
            item.continue();
          } else {
            try { operation(store, kept, (value) => { result = value; }); }
            catch (error) { failure = error; tx.abort(); }
          }
        };
      });
    } finally { db.close(); }
  }
  function checkHandle(handle) {
    if (typeof handle !== "string" || !validHandle(handle))
      throw new Error("Invalid pending sign-in handle");
  }
  return {
    put: async (handle, bytes) => {
      checkHandle(handle);
      if (!(bytes instanceof Uint8Array) || bytes.length === 0 || bytes.length > MAX_BYTES)
        throw new Error("Invalid pending sign-in size");
      const created = Date.now();
      const wrappingKey = await crypto.subtle.generateKey(
        { name: "AES-GCM", length: 256 }, false, ["encrypt", "decrypt"],
      );
      const iv = crypto.getRandomValues(new Uint8Array(12));
      const wrapped = await crypto.subtle.encrypt(
        { name: "AES-GCM", iv, additionalData: aad(handle, created) }, wrappingKey, bytes,
      );
      await transact((store, kept) => {
        // The oldest attempts make room rather than locking out every tab: one
        // whose tab closed at the IdP has no handle left to cancel it with.
        kept.sort((a, b) => a.created - b.created);
        for (const { handle } of kept.slice(0, Math.max(0, kept.length - MAX_RECORDS + 1)))
          store.delete(handle);
        // add refuses accidental handle reuse instead of replacing an attempt.
        store.add({ created, wrappingKey, iv, wrapped }, handle);
      });
    },
    take: async (handle) => {
      checkHandle(handle);
      const record = await transact((store, _kept, done) => {
        const request = store.get(handle);
        request.onsuccess = () => {
          done(request.result);
          store.delete(handle);
        };
      });
      if (!record) return undefined;
      // Decrypt only after deletion commits; two workers cannot consume it.
      if (!live(record, Date.now()) || record.wrappingKey?.extractable !== false ||
          !(record.wrapped instanceof ArrayBuffer) || record.wrapped.byteLength > MAX_BYTES + 16)
        throw new Error("Invalid pending sign-in record");
      return new Uint8Array(await crypto.subtle.decrypt(
        { name: "AES-GCM", iv: record.iv, additionalData: aad(handle, record.created) },
        record.wrappingKey, record.wrapped,
      ));
    },
    delete: async (handle) => {
      checkHandle(handle);
      await transact((store) => store.delete(handle));
    },
  };
})();
