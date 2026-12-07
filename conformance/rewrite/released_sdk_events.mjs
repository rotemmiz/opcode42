import assert from "node:assert/strict";
import { Effect, Stream } from "effect";

const types = ["session.created", "session.deleted"];
const witnessedTypes = ["session.created", "session.renamed", "session.deleted"];
const title = "SDK event fixture";
const renamed = "SDK event fixture renamed";
const timeoutMs = 5000;

function checkConnected(event) {
  assert.equal(event.type, "server.connected");
  assert.equal(typeof event.data.stream, "string");
  assert.ok(event.data.stream.length > 0);
}

function isWitnessEvent(event, sessionID) {
  return event.data?.sessionID === sessionID && witnessedTypes.includes(event.type);
}

function checkEvents(sessionID, directory, filtered, witnessed) {
  assert.deepEqual(filtered.map((event) => event.type), types);
  assert.deepEqual(witnessed.map((event) => event.type), witnessedTypes);
  assert.deepEqual(filtered, [witnessed[0], witnessed[2]]);
  assert.equal(witnessed[0].data.title, title);
  assert.equal(witnessed[0].data.location.directory, directory);
  assert.equal(witnessed[1].data.title, renamed);

  let previousSequence = -1;
  const eventIDs = new Set();
  for (const event of witnessed) {
    assert.equal(event.data.sessionID, sessionID);
    assert.equal(event.durable.aggregateID, sessionID);
    assert.ok(Number.isSafeInteger(event.durable.seq) && event.durable.seq > previousSequence);
    previousSequence = event.durable.seq;
    assert.equal(typeof event.id, "string");
    assert.ok(event.id.length > 0);
    eventIDs.add(event.id);
  }
  assert.equal(eventIDs.size, witnessed.length);

  const normalize = (event) => ({
    type: event.type,
    sequence: event.durable.seq,
    ...(event.data.title === undefined ? {} : { title: event.data.title }),
  });
  return {
    requestedTypes: types,
    connected: true,
    filtered: filtered.map(normalize),
    witnessed: witnessed.map(normalize),
  };
}

export async function verifyPromiseEvents(client, { directory }) {
  const sessionID = "ses_released_sdk_promise_events";
  const controller = new AbortController();
  const { signal } = controller;
  const filtered = client.event.subscribe({ types, signal })[Symbol.asyncIterator]();
  const witness = client.event.subscribe({ signal })[Symbol.asyncIterator]();
  const timer = setTimeout(() => controller.abort(new Error("Promise event fixture timed out")), timeoutMs);

  async function read(iterator) {
    const item = await iterator.next();
    signal.throwIfAborted();
    assert.equal(item.done, false, "SDK event stream ended before the fixture was observed");
    return item.value;
  }

  try {
    const [filteredConnected, witnessConnected] = await Promise.all([read(filtered), read(witness)]);
    checkConnected(filteredConnected);
    checkConnected(witnessConnected);

    const session = await client.session.create({ id: sessionID, title, location: { directory } }, { signal });
    assert.equal(session.id, sessionID);
    await client.session.update({ sessionID, title: renamed }, { signal });
    await client.session.remove({ sessionID }, { signal });

    const selected = [];
    for (const type of types) {
      const event = await read(filtered);
      assert.equal(event.type, type);
      selected.push(event);
    }
    const witnessed = [];
    while (witnessed.length < witnessedTypes.length) {
      const event = await read(witness);
      if (isWitnessEvent(event, sessionID)) witnessed.push(event);
    }
    return checkEvents(sessionID, directory, selected, witnessed);
  } finally {
    clearTimeout(timer);
    controller.abort();
    await Promise.all([filtered.return(), witness.return()]);
  }
}

export function verifyEffectEvents(client, { directory }) {
  const sessionID = "ses_released_sdk_effect_events";
  return Effect.gen(function* () {
    const filtered = yield* Stream.toPull(client.event.subscribe({ types }).pipe(Stream.rechunk(1)));
    const witness = yield* Stream.toPull(client.event.subscribe().pipe(Stream.rechunk(1)));
    const [filteredConnected] = yield* filtered;
    const [witnessConnected] = yield* witness;
    checkConnected(filteredConnected);
    checkConnected(witnessConnected);

    const session = yield* client.session.create({ id: sessionID, title, location: { directory } });
    assert.equal(session.id, sessionID);
    yield* client.session.update({ sessionID, title: renamed });
    yield* client.session.remove({ sessionID });

    const selected = [];
    for (const type of types) {
      const [event] = yield* filtered;
      assert.equal(event.type, type);
      selected.push(event);
    }
    const witnessed = [];
    while (witnessed.length < witnessedTypes.length) {
      const [event] = yield* witness;
      if (isWitnessEvent(event, sessionID)) witnessed.push(event);
    }
    return checkEvents(sessionID, directory, selected, witnessed);
  }).pipe(Effect.scoped, Effect.timeout(timeoutMs));
}
