import { Location } from "@opencode/schema/location"
import { Rpc } from "@opencode/schema/rpc"
import { Schema } from "effect"

const marker = Schema.Struct({ label: Schema.String })
const session = Schema.Struct({ sessionID: Schema.String })
const status = Schema.Struct({ browserAllowed: Schema.Boolean, grantTracked: Schema.Boolean })
const denial = { unavailable: marker }
export const definition = Rpc.define({
  id: "opcode42-effect-rpc-fixture",
  methods: {
    echo: { input: Schema.NumberFromString, output: Schema.NumberFromString },
    failure: { input: Schema.Void, output: Schema.Void, errors: { unavailable: marker } },
    invalidOutput: { input: Schema.Void, output: Schema.Number },
    empty: { input: Schema.Void, output: Schema.Void },
    locationInfo: { input: Schema.Void, output: Location.Info },
    reloadAgent: { input: Schema.Void, output: Schema.Void },
    disposeAgent: { input: Schema.Void, output: Schema.Void },
    reloadSkill: { input: Schema.Void, output: Schema.Void },
    disposeSkill: { input: Schema.Void, output: Schema.Void },
    attach: { input: marker, output: Schema.Void },
    grant: { input: session, output: Schema.Void, errors: denial },
    grantStatus: { input: session, output: status },
    revoke: { input: session, output: Schema.Void },
    assertPermission: { input: Schema.Struct({ sessionID: Schema.String, resource: Schema.String }), output: Schema.String },
    permissionHookEvents: { input: Schema.Void, output: Schema.Array(Schema.Array(Schema.String)) },
    disposePermissionHook: { input: Schema.Void, output: Schema.Void },
    sessionEvents: { input: Schema.Void, output: Schema.Array(Schema.Struct({
      type: Schema.String, sessionID: Schema.String, to: Schema.optional(Schema.String),
    })) },
  },
  events: {
    attached: { schema: marker },
    detached: { schema: marker },
  },
})
