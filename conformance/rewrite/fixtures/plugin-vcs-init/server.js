export default {
  id: "opcode42-vcs-init-fixture",
  async setup(ctx) {
    const provider = {
      name: "Fixture",
      info: async () => ({ branch: {} }),
      branches: async () => [],
      status: async () => [],
      diff: async () => [],
    };
    await ctx.vcs.transform((editor) => {
      editor.add({ ...provider, id: "without-init" });
      editor.add({
        ...provider, id: "fixture-git",
        async init({ directory, canonical, worktree }, { signal }) {
          if (directory !== worktree || canonical !== worktree) throw new Error("Unexpected VCS scope");
          const child = Bun.spawn(["git", "init", "--initial-branch=from-plugin"], {
            cwd: worktree, signal, stdout: "ignore", stderr: "ignore",
          });
          if (await child.exited !== 0) throw new Error("Fixture Git initialization failed");
        },
      });
      editor.add({ ...provider, id: "without-marker", async init() {} });
      editor.add({ ...provider, id: "broken-init", async init() { throw new Error("Fixture failure"); } });
    });
  },
};
