"use strict";

const assert = require("node:assert/strict");
const { createHash } = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");

function sha256(bytes) {
  return createHash("sha256").update(bytes).digest("hex");
}

function shape(request) {
  return new URL(request.url()).pathname
    .replace(/\/session\/ses_[^/]+/, "/session/:id")
    .replace(/\/form\/frm_[^/]+/, "/form/:id")
    .replace(/\/permission\/per_[^/]+/, "/permission/:id")
    .replace(/\/persistent-pty\/pty_[^/]+/, "/persistent-pty/:id");
}

async function requireReleasedAsset(referenceOrigin, response, referencePath) {
  const url = new URL(response.url());
  const reference = await fetch(referenceOrigin + (referencePath ?? url.pathname), {
    redirect: "error",
    signal: AbortSignal.timeout(10000),
  });
  const contentType = response.headers()["content-type"]?.split(";")[0];
  assert.equal(response.status(), 200, `Browser asset status: ${url.pathname}`);
  assert.equal(reference.status, 200, `Released asset status: ${url.pathname}`);
  assert.equal(contentType, reference.headers.get("content-type")?.split(";")[0]);
  const digest = sha256(await response.body());
  assert.equal(digest, sha256(Buffer.from(await reference.arrayBuffer())), `Released asset digest: ${url.pathname}`);
  return { path: url.pathname, content_type: contentType, sha256: digest };
}

async function exerciseTurn(page, settings) {
  await page.getByRole("banner").getByRole("button", { name: "New session", exact: true }).click();

  const composer = page.getByRole("textbox", { name: "Prompt", exact: true });
  await page.getByRole("button", { name: new RegExp(settings.project) }).waitFor();
  if (settings.image) {
    await page.getByRole("button", { name: "Add images and files", exact: true }).click();
    const [chooser] = await Promise.all([
      page.waitForEvent("filechooser"),
      page.getByRole("menuitem", { name: /Images and files/ }).click(),
    ]);
    await chooser.setFiles(settings.image);
    const name = path.basename(settings.image);
    await page.getByRole("main")
      .locator(`[alt="${name}"], [aria-label*="${name}"], [title="${name}"]`).first().waitFor();
  }
  await composer.fill(settings.prompt);
  const [admission] = await Promise.all([
    page.waitForResponse(response =>
      shape(response.request()) === "/api/session/:id/prompt" && response.request().method() === "POST" && response.ok()
    ),
    composer.press("Enter"),
  ]);
  assert.equal(admission.status(), 200);
  const session = new URL(admission.url()).pathname.split("/")[3];
  assert.match(session, /^ses_[A-Za-z0-9]+$/);
  const transcript = page.getByRole("region", { name: "scrollable content" });
  await transcript.getByText("scripted", { exact: true }).waitFor();
  await transcript.getByText(settings.reply, { exact: true }).waitFor();
  await transcript.getByText(settings.prompt, { exact: true }).waitFor();
  const sessionPath = new URL(page.url()).pathname;
  assert(sessionPath.endsWith("/session/" + session));

  const reopen = await page.reload();
  assert.equal(new URL(page.url()).pathname, sessionPath);
  await transcript.getByText(settings.prompt, { exact: true }).waitFor();
  await transcript.getByText(settings.reply, { exact: true }).waitFor();
  let imageEvidence;
  if (settings.image) {
    const image = transcript.getByAltText(path.basename(settings.image), { exact: true });
    await image.waitFor();
    const rendered = await image.evaluate(async node => {
      await node.decode();
      return { source: node.src, width: node.naturalWidth, height: node.naturalHeight };
    });
    const prefix = "data:image/png;base64,";
    assert(rendered.source.startsWith(prefix));
    const renderedHash = sha256(Buffer.from(rendered.source.slice(prefix.length), "base64"));
    assert.equal(renderedHash, sha256(fs.readFileSync(settings.image)));
    imageEvidence = { width: rendered.width, height: rendered.height, sha256: renderedHash };
  }
  await page.screenshot({ path: path.join(settings.output, "transcript.png") });

  const deepAsset = await requireReleasedAsset(settings.referenceOrigin, reopen, "/");
  deepAsset.path = "/server/:origin/session/:id";
  return {
    session_id: session, admission_status: admission.status(), streamed_partial_and_complete: true,
    reloaded_history: true, deep_route_asset: deepAsset,
    ...(imageEvidence && { reloaded_image: imageEvidence }), screenshot: "transcript.png",
  };
}

async function openSession(page, settings, session) {
  const server = Buffer.from(settings.origin).toString("base64url");
  const document = await page.goto(`${settings.origin}/server/${server}/session/${session.session}`);
  await page.getByRole("heading", { name: session.title, exact: true }).waitFor();
  const asset = await requireReleasedAsset(settings.referenceOrigin, document, "/");
  return { ...asset, path: "/server/:origin/session/:id" };
}

async function exerciseDecisions(page, settings) {
  const { question, permission } = settings.decisions;
  const mutation = requestPath => page.waitForResponse(response =>
    new URL(response.url()).pathname === requestPath && response.request().method() === "POST"
  );
  const main = page.getByRole("main");

  const questionAsset = await openSession(page, settings, question);
  await main.getByRole("option", { name: question.answer.q0, exact: true }).click();
  await main.getByRole("button", { name: "Question 2", exact: true }).click();
  for (const name of question.answer.q1) {
    await main.getByRole("option", { name, exact: true }).click();
  }
  await page.screenshot({ path: path.join(settings.output, "question.png") });
  const [form] = await Promise.all([
    mutation(`/api/session/${question.session}/form/${question.id}/reply`),
    main.getByRole("button", { name: "Send", exact: true }).click(),
  ]);
  assert.equal(form.status(), 204);
  assert.deepEqual(form.request().postDataJSON(), { answer: question.answer });
  await main.getByRole("button", { name: "Question 2", exact: true }).waitFor({ state: "hidden" });

  const permissionAsset = await openSession(page, settings, permission);
  await main.getByText(permission.resource, { exact: true }).waitFor();
  const allow = main.getByRole("button", { name: "Allow once", exact: true });
  await allow.waitFor();
  await page.screenshot({ path: path.join(settings.output, "permission.png") });
  const [approval] = await Promise.all([
    mutation(`/api/session/${permission.session}/permission/${permission.id}/reply`),
    allow.click(),
  ]);
  assert.equal(approval.status(), 204);
  assert.deepEqual(approval.request().postDataJSON(), { decision: "once" });
  await allow.waitFor({ state: "hidden" });
  return {
    question: { reply_status: form.status(), answer: question.answer, deep_route_asset: questionAsset,
      screenshot: "question.png" },
    permission: { reply_status: approval.status(), decision: "once", deep_route_asset: permissionAsset,
      screenshot: "permission.png" },
  };
}

async function exerciseWorkspace(page, settings) {
  const workspace = settings.workspace;
  const workingDiff = page.waitForResponse(response => {
    const url = new URL(response.url());
    return url.pathname === "/api/vcs/diff" && url.searchParams.get("mode") === "working"
      && url.searchParams.get("untracked") === "folders";
  });
  const deepRouteAsset = await openSession(page, settings, workspace);
  await page.getByRole("button", { name: "Toggle review", exact: true }).click();
  const review = page.getByRole("complementary", { name: "Review and files" });
  await review.getByRole("button", { name: /Review 2 files changed/ }).click();
  const diff = await workingDiff;
  assert.equal(diff.status(), 200);
  assert.equal(new URL(diff.url()).searchParams.get("location[directory]"), workspace.directory);
  await review.getByText(workspace.original, { exact: true }).first().waitFor();
  await review.getByText(workspace.updated, { exact: true }).first().waitFor();
  await page.screenshot({ path: path.join(settings.output, "tracked-diff.png") });
  await review.getByRole("treeitem", { name: workspace.untracked, exact: true }).click();
  await review.getByText(workspace.added, { exact: true }).first().waitFor();
  await page.screenshot({ path: path.join(settings.output, "untracked-diff.png") });

  const sessionTerminal = `/api/experimental/session/${workspace.session}/terminal`;
  const sockets = [];
  const terminalResponses = [];
  let outputTail = "";
  page.on("response", response => {
    if (new URL(response.url()).pathname.startsWith("/api/experimental/persistent-pty/")) {
      terminalResponses.push(response);
    }
  });
  page.on("websocket", socket => {
    const address = new URL(socket.url());
    if (!address.pathname.startsWith("/api/experimental/persistent-pty/")) return;
    sockets.push(address);
    socket.on("framereceived", frame => {
      outputTail = (outputTail + frame.payload.toString()).slice(-16384);
    });
  });
  await review.getByRole("button", { name: "Add tab", exact: true }).click();
  const [created] = await Promise.all([
    page.waitForResponse(response =>
      new URL(response.url()).pathname === sessionTerminal && response.request().method() === "POST"
    ),
    review.getByRole("button", { name: /^Terminal/ }).click(),
  ]);
  assert.equal(created.status(), 200);
  const pty = (await created.json()).data;
  assert.equal(pty.sessionID, workspace.session);
  assert.equal(pty.cwd, workspace.directory);
  assert.equal(pty.status, "running");
  const ptyPath = "/api/experimental/persistent-pty/" + pty.id;
  const input = review.locator('[data-component="terminal"] textarea');
  await input.waitFor({ state: "attached" });
  const waitForOutput = async (predicate, message) => {
    const deadline = Date.now() + 12000;
    while (!predicate(outputTail) && Date.now() < deadline) await page.waitForTimeout(40);
    assert(predicate(outputTail), message);
  };
  await waitForOutput(output => output.length > 0, "The released browser did not receive initial terminal output");
  await input.focus();
  const expectedOutput = "BROWSER_NATIVE_OUT";
  await page.keyboard.type("printf 'BROWSER_%s_OUT\\n' 'NATIVE'");
  await page.keyboard.press("Enter");
  await waitForOutput(output => output.includes(expectedOutput),
    "Released browser persistent terminal did not receive shell output");
  assert.equal(sockets.length, 1);
  assert.equal(sockets[0].pathname, ptyPath + "/connect");
  assert.equal(sockets[0].searchParams.get("input_protocol"), "1");
  const terminalResponse = suffix => terminalResponses.find(response => new URL(response.url()).pathname === ptyPath + suffix);
  const snapshot = terminalResponse("/snapshot");
  const ticket = terminalResponse("/connect-token");
  assert.equal(snapshot?.status(), 200);
  assert.equal(ticket?.status(), 200);
  assert.equal(ticket.request().method(), "POST");
  assert.equal(await ticket.request().headerValue("x-opencode-ticket"), "1");
  const issued = (await ticket.json()).data.ticket;
  assert(typeof issued === "string" && issued.length > 0 && sockets[0].searchParams.get("ticket") === issued,
    "The persistent terminal WebSocket did not use the issued ticket");
  await page.screenshot({ path: path.join(settings.output, "terminal.png") });
  const [removed] = await Promise.all([
    page.waitForResponse(response =>
      new URL(response.url()).pathname === ptyPath && response.request().method() === "DELETE"
    ),
    review.getByRole("tablist").getByRole("button", { name: "Close tab" }).last().click(),
  ]);
  assert.equal(removed.status(), 204);
  await review.getByRole("tab", { name: "Terminal 1", exact: true }).waitFor({ state: "hidden" });
  return {
    working_diff_status: diff.status(), deep_route_asset: deepRouteAsset,
    terminal: { id: pty.id, created: created.status(), snapshot: snapshot.status(), ticket: ticket.status(),
      output: expectedOutput, removed: removed.status(), ticketed_websocket: true,
      input_protocol: 1, screenshot: "terminal.png" },
    screenshots: ["tracked-diff.png", "untracked-diff.png"],
  };
}

async function exercise(page, context, settings) {
  const traffic = [];
  const assetResponses = [];
  page.on("response", response => {
    const request = response.request();
    const url = new URL(request.url());
    if (url.origin !== settings.origin) return;
    if (url.pathname.startsWith("/api/")) {
      traffic.push({ method: request.method(), path: shape(request), status: response.status() });
    } else if (request.method() === "GET" && request.resourceType() !== "document") {
      assetResponses.push(requireReleasedAsset(settings.referenceOrigin, response)
        .then(asset => ({ asset }), error => ({ error })));
    }
  });

  const anonymous = await context.request.get(settings.origin + "/api/info", { maxRedirects: 0 });
  assert.equal(anonymous.status(), 401);
  const pairPath = "/auth/connect/" + encodeURIComponent(settings.pairingCode);
  const pairing = page.waitForResponse(response => new URL(response.url()).pathname === pairPath);
  const initialInfo = page.waitForResponse(response => shape(response.request()) === "/api/info" && response.ok());
  const homepage = await page.goto(settings.origin + pairPath);
  assert.equal(new URL(page.url()).origin, settings.origin);
  assert.equal(new URL(page.url()).pathname, "/");
  const paired = await pairing;
  assert.equal(paired.status(), 302);
  const replay = await fetch(settings.origin + pairPath, {
    headers: { accept: "application/json" }, redirect: "error", signal: AbortSignal.timeout(10000),
  });
  assert.equal(replay.status, 401);
  await replay.body?.cancel();
  const homeAsset = await requireReleasedAsset(settings.referenceOrigin, homepage);
  assert.equal(homeAsset.content_type, "text/html");
  const info = await (await initialInfo).json();
  assert.equal(info.version, settings.version);
  const cookies = await context.cookies(settings.origin);
  assert(cookies.some(cookie => cookie.name.startsWith("opencode_session_") && cookie.httpOnly && cookie.sameSite === "Lax"));

  let journey;
  try {
    await page.getByLabel("Add project", { exact: true }).click();
    const picker = page.getByRole("dialog", { name: "Open project" });
    await picker.getByRole("group", { name: "Recent" }).getByRole("button", { name: new RegExp(settings.project) }).click();
    await picker.getByRole("button", { name: "Select folder", exact: true }).click();
    await picker.waitFor({ state: "hidden" });
    if (settings.decisions) journey = await exerciseDecisions(page, settings);
    else if (settings.workspace) journey = await exerciseWorkspace(page, settings);
    else journey = await exerciseTurn(page, settings);
  } catch (error) {
    fs.writeFileSync(path.join(settings.output, "api-traffic.json"), JSON.stringify(traffic, null, 2));
    throw error;
  }
  const assets = new Map([[homeAsset.path, homeAsset]]);
  for (const pending of assetResponses) {
    const { asset, error } = await pending;
    if (error) throw error;
    assets.set(asset.path, asset);
  }
  const assetEvidence = [...assets.values()];
  assert(assetEvidence.some(asset => asset.path.endsWith(".js")));
  assert(assetEvidence.some(asset => asset.path.endsWith(".css")));
  assert(traffic.some(row => row.path === "/api/event" && row.status === 200));
  const observed = new Set(traffic.map(row => `${row.method} ${row.path} ${row.status}`));
  if (!settings.decisions && !settings.workspace) {
    for (const status of ["GET /api/agent 200", "GET /api/config 200", "GET /api/model 200", "GET /api/provider 200",
      "POST /api/session/:id/model 204", "POST /api/session/:id/view 204"]) {
      assert(observed.has(status), `Missing successful browser request: ${status}`);
    }
  }
  return {
    anonymous_status: anonymous.status(), pairing_status: paired.status(), replay_status: replay.status,
    paired_cookie_http_only: true,
    same_origin_version: info.version, project: settings.project,
    verified_asset_responses: assetResponses.length,
    assets: assetEvidence.sort((a, b) => a.path.localeCompare(b.path)),
    observed_statuses: [...observed].sort(),
    ...journey,
  };
}

async function main() {
  const settings = JSON.parse(fs.readFileSync(0, "utf8"));
  const { chromium } = require(settings.playwright);
  const browser = await chromium.launch({
    executablePath: settings.browser, chromiumSandbox: true,
    args: ["--disable-background-networking"],
  });
  try {
    const context = await browser.newContext({
      serviceWorkers: "block", locale: "en-US", viewport: { width: 1280, height: 800 },
    });
    await context.route("**/*", route =>
      new URL(route.request().url()).origin === settings.origin ? route.continue() : route.abort()
    );
    const websocketOrigin = settings.origin.replace("http://", "ws://");
    await context.routeWebSocket("**/*", route =>
      new URL(route.url()).origin === websocketOrigin ? route.connectToServer() : route.close({ code: 1008 })
    );
    const page = await context.newPage();
    page.setDefaultTimeout(15000);
    const evidence = await exercise(page, context, settings);
    console.log(JSON.stringify({ chromium: browser.version(), ...evidence }));
  } finally {
    await browser.close();
  }
}

main().catch(error => {
  console.error(error.message);
  process.exitCode = 1;
});
