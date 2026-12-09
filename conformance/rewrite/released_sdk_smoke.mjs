import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { OpenCode as PromiseClient, isUnauthorizedError } from "@opencode/client";
import { OpenCode as EffectClient } from "@opencode/client/effect";
import { Effect } from "effect";
import { FetchHttpClient, HttpClient, HttpClientRequest } from "effect/http";
import { verifyEffectEvents, verifyPromiseEvents } from "./released_sdk_events.mjs";
import { verifyEffectRPC, verifyPromiseRPC } from "./released_sdk_rpc.mjs";

const fixture = JSON.parse(readFileSync(process.argv[2], "utf8"));
const { baseUrl, directory, sessionID, version, title, messages } = fixture;
const authorization = `Basic ${Buffer.from(`opencode:${process.env.OPENCODE_PASSWORD}`).toString("base64")}`;
const history = { sessionID, order: "asc", limit: 2 };

function check(info, page, session, first, remaining, end) {
  assert.equal(info.version, version);
  assert.equal(info.pid, fixture.pid);
  assert.equal(session.id, sessionID);
  assert.equal(session.title, title);
  assert.equal(session.location.directory, directory);
  assert.deepEqual(page.data.map((row) => row.id), [sessionID]);
  assert.equal(first.data.length, 2);
  assert.equal(typeof first.cursor.next, "string");
  assert.equal(remaining.data.length, 2);
  assert.deepEqual(end.data, []);
  const observed = [...first.data, ...remaining.data].map((row) => ({
    id: row.id,
    type: row.type,
    text: row.type === "user" ? row.text : row.content.find((part) => part.type === "text").text,
  }));
  assert.deepEqual(observed, messages);
  return {
    version: info.version, sessionID: session.id, title: session.title, unauthorized: true,
    historyPageSizes: [first.data.length, remaining.data.length, end.data.length],
    messages: observed,
  };
}

await assert.rejects(PromiseClient.make({ baseUrl }).server.info(), isUnauthorizedError);
const promise = PromiseClient.make({ baseUrl, headers: { Authorization: authorization } });
const promiseInfo = await promise.server.info();
const promiseSessions = await promise.session.list({ directory });
const promiseSession = await promise.session.get({ sessionID });
const first = await promise.message.list(history);
const remaining = await promise.message.list({ sessionID, cursor: first.cursor.next });
const promiseResult = check(
  promiseInfo,
  promiseSessions,
  promiseSession,
  first,
  remaining,
  await promise.message.list({ sessionID, cursor: remaining.cursor.next }),
);
promiseResult.events = await verifyPromiseEvents(promise, fixture);
promiseResult.rpc = await verifyPromiseRPC(promise, fixture);

const effectResult = await Effect.runPromise(
  Effect.gen(function* () {
    const unauthenticated = yield* EffectClient.make({ baseUrl });
    const rejected = yield* Effect.flip(unauthenticated.server.info());
    assert.equal(rejected._tag, "UnauthorizedError");

    const http = yield* HttpClient.HttpClient;
    const authenticated = HttpClient.mapRequest(http, HttpClientRequest.setHeader("Authorization", authorization));
    const client = yield* EffectClient.make({ baseUrl }).pipe(Effect.provideService(HttpClient.HttpClient, authenticated));
    const info = yield* client.server.info();
    const sessions = yield* client.session.list({ directory });
    const session = yield* client.session.get({ sessionID });
    const page = yield* client.message.list(history);
    const rest = yield* client.message.list({ sessionID, cursor: page.cursor.next });
    const result = check(
      info,
      sessions,
      session,
      page,
      rest,
      yield* client.message.list({ sessionID, cursor: rest.cursor.next }),
    );
    return {
      ...result,
      events: yield* verifyEffectEvents(client, fixture),
      rpc: yield* verifyEffectRPC(client, fixture),
    };
  }).pipe(Effect.provide(FetchHttpClient.layer)),
);
assert.deepEqual(effectResult, promiseResult);
console.log(JSON.stringify({ promise: promiseResult, effect: effectResult }));
