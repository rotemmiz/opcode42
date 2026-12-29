import type { ToolEditor } from "@opencode/plugin/effect/tool"
import { Tool } from "@opencode/schema/tool"
import { Effect, JsonSchema, Schema, SchemaRepresentation } from "effect"

type Transform = (editor: Pick<ToolEditor, "add" | "namespace">) => void
type Invocation = { name: string; revision: number; input: unknown; context: Omit<Tool.Context, "progress" | "tool"> }
type RunScoped = <T>(run: (signal: AbortSignal) => Promise<T>, signal?: AbortSignal) => Promise<T>
type Published = {
  name: string
  path: string
  permission: string
  direct: { description: string; inputSchema: object }
  codemode?: { description: string; inputSchema: object; outputSchema?: object }
}

const validSegment = /^[A-Za-z0-9_-]+$/
const validNamespace = (name: string) => name.split(".").every((segment) => validSegment.test(segment))

function describe(schema: Tool.ValueSchema<any> | undefined): JsonSchema.JsonSchema {
  if (schema === undefined) return {}
  if (!Schema.isSchema(schema)) {
    if (typeof schema !== "object" || schema === null || "~standard" in schema) throw new Error("expected an Effect or JSON schema")
    return schema
  }
  const { schema: json, definitions } = Schema.toJsonSchemaDocument(schema, { onExcessProperty: "error" })
  return Object.keys(definitions).length === 0 ? json : { ...json, $defs: definitions }
}

function codec(schema: Tool.ValueSchema<any> | undefined) {
  if (schema === undefined || Schema.isSchema(schema)) return schema
  const json = describe(schema)
  const document = typeof json.$schema === "string" && json.$schema.includes("draft-07")
    ? JsonSchema.fromSchemaDraft07(json) : JsonSchema.fromSchemaDraft2020_12(json)
  return Schema.make<Schema.Codec<unknown>>(SchemaRepresentation.fromJsonSchemaDocument(document).ast)
}

export function effectToolEditor(
  register: (name: string, execute: (...args: any[]) => unknown, info: unknown) => void,
  runScoped: RunScoped,
) {
  type Entry = { descriptor: Published; execute: (invocation: Invocation, signal?: AbortSignal) => Promise<unknown> }
  const transforms = new Set<{ apply: (tools: Map<string, Entry>, namespaces: Map<string, string>) => void }>()
  let tools = new Map<string, Entry>()
  let namespaces = new Map<string, string>()
  let revision = 0
  let registered = false
  const decodeContent = Schema.decodeUnknownEffect(Schema.Array(Tool.Content))
  const reload = Effect.sync(() => {
    const next = new Map<string, Entry>()
    const descriptions = new Map<string, string>()
    for (const { apply } of transforms) apply(next, descriptions)
    tools = next
    namespaces = descriptions
    revision++
  })

  return {
    reload: () => reload,
    transform: (transform: Transform) => Effect.gen(function* () {
      const run = Effect.runPromiseWith(yield* Effect.context())
      if (!registered) {
        register("tool.effect.catalog", () => ({ revision, namespaces: Object.fromEntries(namespaces),
          tools: [...tools.values()].map(({ descriptor }) => descriptor) }), true)
        register("tool.effect.execute", (invocation: Invocation, signal?: AbortSignal) => {
          const tool = tools.get(invocation.name)
          if (revision !== invocation.revision || !tool || (invocation.context.codemode && !tool.descriptor.codemode))
            throw new Error(`Tool ${invocation.name} is unavailable`)
          return tool.execute(invocation, signal)
        }, true)
        registered = true
      }
      const registration = { apply: (next: Map<string, Entry>, descriptions: Map<string, string>) => transform({
        namespace({ name, description }) {
          if (validNamespace(name) && typeof description === "string") descriptions.set(name, description)
        },
        add(tool) {
          const shortName = tool.name.replace(/[^A-Za-z0-9_-]/g, "_")
          const namespace = tool.options?.namespace
          if (!validSegment.test(shortName) || (namespace !== undefined && !validNamespace(namespace))) return
          const path = namespace === undefined ? shortName : `${namespace}.${shortName}`
          const name = path.replaceAll(".", "_")
          if (name === "execute") return
          const code = tool.options?.codemode
          const override = typeof code === "object" ? code : undefined
          try {
            const direct = { description: tool.description, inputSchema: describe(tool.input) }
            const directInput = codec(tool.input)
            const codeInput = override?.input === undefined ? directInput : codec(override.input)
            const codeOutput = override?.output ?? tool.output
            const codemode = code === false ? undefined : {
              description: override?.description ?? tool.description, inputSchema: describe(override?.input ?? tool.input),
              outputSchema: codeOutput === undefined ? undefined : describe(codeOutput),
            }
            const invoke = Effect.fn("Plugin.effectTool")(function* ({ input, context }: Invocation) {
              const inputSchema = context.codemode ? codeInput : directInput
              const outputSchema = context.codemode ? codeOutput : tool.output
              const decoded = Schema.isSchema(inputSchema)
                ? yield* Schema.decodeUnknownEffect(inputSchema)(input).pipe(
                    Effect.mapError((error) => new Tool.Error({ message: `Invalid arguments for tool "${name}": ${error.message}` })),
                  )
                : input
              const result = yield* tool.execute(decoded, {
                ...context,
                progress: () => Effect.die(new Error("Effect tool progress is unavailable")),
                tool: { call: () => Effect.fail(new Tool.Error({ message: "Nested Effect tool calls are unavailable" })) },
              })
              if (outputSchema === undefined && result.output !== undefined)
                return yield* new Tool.Error({ message: "Tool result declared output without an output schema" })
              if (outputSchema !== undefined && result.output === undefined)
                return yield* new Tool.Error({ message: "Tool did not return its declared output" })
              const output = Schema.isSchema(outputSchema)
                ? yield* Schema.encodeUnknownEffect(outputSchema)(result.output).pipe(
                    Effect.mapError((error) => new Tool.Error({ message: `Tool returned an invalid value for its output schema: ${error.message}` })),
                  )
                : result.output === undefined ? undefined : yield* Schema.decodeUnknownEffect(Schema.Json)(result.output)
              const content = typeof result.content === "string" ? [{ type: "text", text: result.content }] :
                result.content?.length ? result.content : [{ type: "text", text: typeof output === "string" ? output : JSON.stringify(output) ?? "undefined" }]
              return { output, content: yield* decodeContent(content), metadata: result.metadata }
            })
            next.set(name, { descriptor: { name, path, permission: tool.options?.permission ?? name, direct, codemode },
              execute: (invocation, signal) => runScoped((active) => run(invoke(invocation), { signal: active }), signal) })
          } catch (error) {
            console.error(`Skipping invalid tool registration ${name}`, error)
          }
        },
      }) }
      const dispose = Effect.suspend(() => transforms.delete(registration) ? reload : Effect.void)
      transforms.add(registration)
      yield* Effect.addFinalizer(() => dispose)
      yield* reload
      return { dispose }
    }),
  }
}
