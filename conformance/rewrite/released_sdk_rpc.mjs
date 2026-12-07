import assert from "node:assert/strict";
import { Rpc } from "@opencode/schema/rpc";
import { Effect, Schema } from "effect";

const outputSchema = Schema.Struct({
  command: Schema.String,
  last: Schema.NullOr(Schema.Struct({
    sessionID: Schema.String,
    text: Schema.String,
    count: Schema.Number,
  })),
});
const inputSchema = { type: "object", additionalProperties: false };
const promiseDefinition = Rpc.define({
  id: "opcode42-tui-extension-fixture",
  methods: { status: { input: inputSchema, output: Schema.toStandardSchemaV1(outputSchema) } },
  events: {},
});
const effectDefinition = Rpc.define({
  ...promiseDefinition,
  methods: { status: { input: inputSchema, output: outputSchema } },
});

function check(output, alternateOutput, invalidInput, missingLocation, alternate) {
  const marker = {
    command: "fixture-extension",
    last: { sessionID: alternate.sessionID, text: alternate.text, count: 1 },
  };
  // Released V2 exposes the same plugin storage key in both valid locations.
  assert.deepEqual(output, marker);
  assert.deepEqual(alternateOutput, marker);
  assert.deepEqual(invalidInput, {
    type: "rpc.invalid_input",
    message: 'Expected never\n  at ["unexpected"]',
  });
  assert.equal(missingLocation._tag, "LocationNotFoundError");
  assert.equal(missingLocation.location.directory, alternate.missingDirectory);
  return { output, alternateOutput, invalidInput, missingLocation: { type: missingLocation._tag } };
}

export async function verifyPromiseRPC(client, fixture) {
  const rpc = client.rpc(promiseDefinition);
  const options = { location: { directory: fixture.directory } };
  const output = await rpc.status({}, options);
  const alternateOutput = await rpc.status({}, { location: { directory: fixture.rpcAlternate.directory } });
  const invalidInput = await rpc.status({ unexpected: true }, options).then(
    () => assert.fail("RPC status accepted an unexpected field"),
    (error) => error,
  );
  const missingLocation = await rpc.status({}, { location: { directory: fixture.rpcAlternate.missingDirectory } }).then(
    () => assert.fail("RPC status accepted a missing directory"),
    (error) => error,
  );
  return check(output, alternateOutput, invalidInput, missingLocation, fixture.rpcAlternate);
}

export function verifyEffectRPC(client, fixture) {
  return Effect.gen(function* () {
    const rpc = client.rpc(effectDefinition);
    const options = { location: { directory: fixture.directory } };
    const output = yield* rpc.status({}, options);
    const alternateOutput = yield* rpc.status({}, { location: { directory: fixture.rpcAlternate.directory } });
    const invalidInput = yield* Effect.flip(rpc.status({ unexpected: true }, options));
    const missingLocation = yield* Effect.flip(
      rpc.status({}, { location: { directory: fixture.rpcAlternate.missingDirectory } }),
    );
    return check(output, alternateOutput, invalidInput, missingLocation, fixture.rpcAlternate);
  });
}
