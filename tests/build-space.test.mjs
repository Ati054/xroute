import assert from "node:assert/strict";
import test from "node:test";
import { checkedBuild, parseDf, requireBuildSpace } from "../scripts/check-build-space.mjs";

const GiB = 1024n ** 3n;
const df = "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/test 64000000 10000000 52428800 16% /\n";

test("build reserve checks every filesystem and accepts the boundary", () => {
  requireBuildSpace([{ name: "host", available: 8n * GiB }, { name: "guest", available: 11n * GiB }]);
  assert.throws(() => requireBuildSpace([{ name: "host", available: 11n * GiB }, { name: "guest", available: 8n * GiB - 1n }]), /guest/);
  assert.throws(() => requireBuildSpace([]), /No build filesystems/);
  for (const minimum of [0, -1, 1.5, NaN, 1025]) assert.throws(() => requireBuildSpace([{ name: "host", available: 50n * GiB }], minimum));
});

test("df parsing uses available rather than total or used space", () => {
  assert.equal(parseDf(df)[0].available, 50n * GiB);
  for (const malformed of ["", "header\ninvalid", df.replace("52428800", "unknown")]) assert.throws(() => parseDf(malformed));
});

test("insufficient host space prevents the build command", () => {
  let spawned = false;
  assert.throws(() => checkedBuild(["--", "go", "build"], {
    statfs: () => ({ bavail: 1n, bsize: GiB }),
    spawn: () => { spawned = true; }, report: () => {},
  }), /Insufficient/);
  assert.equal(spawned, false);
});

test("a low Windows workspace or WSL storage volume prevents WSL startup", () => {
  for (const [workspaceGiB, expected] of [[1n, []], [50n, ["powershell.exe"]]]) {
    const commands = [];
    const storage = "D:\\test-wsl";
    assert.throws(() => checkedBuild(["--wsl", "test-distro", "--", "go", "build"], {
      platform: "win32", report: () => {},
      statfs: (path) => ({ bavail: path.endsWith("test-wsl") ? 1n : workspaceGiB, bsize: GiB }),
      spawn: (command, _args, options) => {
        commands.push(command);
        assert.equal(command, "powershell.exe");
        assert.equal(options.env.XROUTE_BUILD_SPACE_WSL, "test-distro");
        return { status: 0, stdout: `${storage}\r\n` };
      },
    }), /Insufficient build space/);
    assert.deepEqual(commands, expected);
  }
});

test("unknown Windows backing storage prevents WSL startup", () => {
  const commands = [];
  assert.throws(() => checkedBuild(["--wsl", "missing-distro"], {
    platform: "win32", report: () => {}, statfs: () => ({ bavail: 50n, bsize: GiB }),
    spawn: (command) => { commands.push(command); return { status: 1, stdout: "" }; },
  }), /Cannot verify the Windows storage location/);
  assert.deepEqual(commands, ["powershell.exe"]);
});

test("WSL check failure and low guest space prevent the build command", () => {
  for (const response of [{ status: 1 }, { status: 0, stdout: df.replace("52428800", "1024") }, { error: new Error("timeout") }]) {
    const commands = [];
    assert.throws(() => checkedBuild(["--wsl", "test-distro", "--", "go", "build"], {
      platform: "linux", statfs: () => ({ bavail: 50n, bsize: GiB }),
      spawn: (command) => { commands.push(command); return response; }, report: () => {},
    }));
    assert.deepEqual(commands, ["wsl.exe"]);
  }
});

test("checked build preserves command arguments and exit status without a shell", () => {
  const commands = [];
  const status = checkedBuild(["--wsl", "test-distro", "--", "go", "test", "./internal/agent"], {
    platform: "win32", statfs: () => ({ bavail: 50n, bsize: GiB }), report: () => {},
    spawn: (command, args, options) => {
      commands.push({ command, args, options });
      if (command === "powershell.exe") return { status: 0, stdout: "D:\\test-wsl\r\n" };
      return command === "wsl.exe" ? { status: 0, stdout: df } : { status: 3 };
    },
  });
  assert.equal(status, 3);
  assert.equal(commands[1].options.timeout, 30000);
  assert.equal(commands[1].args[commands[1].args.indexOf("--cd") + 1], "/");
  assert.equal(commands[1].options.cwd, process.env.SystemRoot);
  assert.deepEqual(commands[2], { command: "go", args: ["test", "./internal/agent"], options: { stdio: "inherit" } });
});
