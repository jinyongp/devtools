"use strict";
let valueEnv = "";
let editorGeneration = 0;

function field(parent, label, initial = "", type = "text") {
  const wrapper = text("label", label, parent);
  const input = document.createElement(type === "textarea" ? "textarea" : "input");
  if (type !== "textarea") input.type = type;
  input.value = initial; input.autocomplete = "off";
  if (type === "password") input.autocomplete = "new-password";
  wrapper.append(input); return input;
}
function button(parent, label, action) {
  const b = text("button", label, parent); b.type = "button"; b.onclick = action; return b;
}
function edit(title, build, request, after = () => load(), destructive = false) {
  const dialog = $("editor"), form = $("edit-form"), fields = $("editor-fields");
  const owner = ++editorGeneration;
  const ownsEditor = () => editorGeneration === owner && dialog.open;
  fields.replaceChildren(); $("editor-title").textContent = title;
  $("editor-target").textContent = `Profile: ${profile || "new selection"}`;
  $("editor-error").textContent = "";
  $("editor-save").textContent = destructive ? "Confirm change" : "Save";
  $("editor-save").disabled = false; $("editor-cancel").disabled = false;
  const read = build(fields);
  let pending = null, busy = false, reviewed = false, review = null;
  const clearVaultInput = () => { if (pending?.domain === "vault" && pending.vault) pending.vault.passphrase = ""; };
  const controls = () => Array.from(form.querySelectorAll("input,textarea,select,button"));
  const fixed = new Set(controls().filter(c => c.disabled));
  dialog.oncancel = event => { if (busy) event.preventDefault(); };
  $("editor-cancel").onclick = () => dialog.close();
  dialog.onclose = () => {
    if (editorGeneration !== owner || dialog.open) return;
    clearVaultInput(); pending = null; fields.replaceChildren(); form.onsubmit = null;
  };
  form.onsubmit = async event => {
    event.preventDefault(); if (busy || !ownsEditor()) return;
    try {
      busy = true;
      if (!pending) {
        pending = request(read());
        if (review && review.target === editTarget(pending)) {
          if (pending.domain === "task") pending.options["if-match"] = review.token;
          else pending.change.if_match = review.token;
        }
      }
      controls().forEach(c => c.disabled = true);
      if (pending.domain === "values" && !pending.change.if_match && !pending.change.import?.preview) {
        const target = await observeNewValue(pending);
        if (!ownsEditor()) return;
        pending.change.if_match = target;
      }
      if (pending.change?.import && !pending.change.import.preview && !reviewed && pending.change.import.variables.length) {
        const preview = await previewImport(pending);
        if (!ownsEditor()) return;
        pending.change.if_match = preview.apply_token;
        reviewed = true;
      }
      if (pending.action === "workstream.edited" && !reviewed) {
        const preview = (await api("/api/actions", {...pending, options:{...pending.options, "dry-run":"true"}})).data;
        if (!ownsEditor()) return;
        pending.options["if-match"] = preview.apply_token;
        reviewed = true; busy = false;
        $("editor-error").textContent = `Preview: ${preview.changes.length} changes, ${preview.effects.length} related adjustments, ${preview.impact.affected_ids.length} affected items. ${preview.issues.length} coverage issues. Confirm to save these changes. ${preview.issues.map(issue => issue.message).join(" ")}`;
        $("editor-save").disabled = false; $("editor-cancel").disabled = false;
        $("editor-save").textContent = "Confirm change";
        return;
      }
      let response;
      if (pending.local) response = pending.local();
      else {
        const request = api("/api/actions", pending);
        clearVaultInput();
        response = (await request).data;
      }
      clearVaultInput();
      if (!ownsEditor()) return;
      pending = null; busy = false;
      await new Promise(resolve => { dialog.addEventListener("close", resolve, {once:true}); dialog.close(); });
      if (editorGeneration === owner) await after(response, () => editorGeneration === owner);
    } catch (error) {
      if (!ownsEditor()) return;
      const vaultInput = pending?.domain === "vault";
      if (vaultInput) { clearVaultInput(); pending = null; }
      let explanation = "";
      if (error.responded && error.code === "revision_conflict" && pending) {
        try {
          review = await currentEdit(pending);
          explanation = " " + review.message + " Review your draft before retrying.";
        } catch { explanation = " Could not refresh the target. Your draft is still open."; }
        if (!ownsEditor()) return;
      }
      if (error.responded) { pending = null; reviewed = false; }
      busy = false;
      $("editor-error").textContent = error.message + (vaultInput ? " Passphrase cleared. Check vault status before trying again." : pending ? " Retry sends the same request." : explanation);
      controls().forEach(c => c.disabled = fixed.has(c) || (!!pending && c.id !== "editor-save" && c.id !== "editor-cancel"));
      $("editor-save").textContent = vaultInput ? "Unlock vault" : pending ? "Retry" : review ? "Review and retry" : "Save";
    }
  };
  dialog.showModal(); fields.querySelector("input,textarea,select")?.focus();
}
function editTarget(req) {
  const c = req.change;
  return JSON.stringify([req.profile, req.action, req.target, c?.action, c?.key, c?.env, c?.bundle?.name]);
}
async function currentEdit(req) {
  const target = editTarget(req);
  if (req.domain === "values") return {target, ...await currentValueEdit(req)};
  const workstream = req.action.startsWith("workstream.") || ["spec.set","plan.set"].includes(req.action);
  const current = await api("/api/query?" + new URLSearchParams({profile:req.profile, id:req.target, command:workstream ? "workstream context" : "context"}), undefined, undefined, false);
  if (!current.edit_token || current.truncated) throw Error("Incomplete context");
  const touched = new Set(req.body.operations?.map(op => op.id) || []);
  const related = (current.tasks || []).filter(t => touched.has(t.id) || req.action === "workstream.cancel" && t.state === "open");
  const describe = item => [item.title, item.state, item.description, ...(item.depends_on || [])].filter(Boolean).join(" / ");
  const rows = [current.item, ...related].map(describe);
  if (req.action === "spec.set") rows.push(current.documents?.spec?.body);
  if (req.body.operations?.some(op => op.op === "plan.update")) rows.push(current.documents?.plan?.body);
  return {target, token:current.edit_token, message:"Current state: " + rows.filter(Boolean).join(" | ")};
}
function valueRequest(view, action, body, token) {
  const condition = token ?? (body.key ? view.items?.find(i => i.key === body.key)?.edit_token :
    body.bundle ? view.bundle_tokens?.[body.bundle.name] : action.startsWith("env.") ? view.env_tokens?.[body.env] : undefined);
  return {domain:"values", profile:view.profile, change:{action, if_match:condition, request_id:crypto.randomUUID(), ...body}};
}

function taskRequest(action, target, body, token, extra = {}, targetProfile = profile) {
  return {domain:"task",profile:targetProfile,action,target,body,options:{"request-id":crypto.randomUUID(),...(target ? {"if-match":token} : {}),...extra}};
}
function createItem() {
  const current=profile, workstream=scope==="workstreams", owner=ws;
  edit(workstream?"Create workstream":"Create task",p=>{const title=field(p,"Title"),description=field(p,"Description","","textarea");return()=>({title:title.value,description:description.value,...(!workstream&&owner?{workstream_id:owner}:{})});},body=>taskRequest(workstream?"workstream.create":"task.add","",body,null,{},current));
}
$("values-nav").onclick=()=>{scope="values";ws="";load();};
$("create-item").onclick=createItem;
