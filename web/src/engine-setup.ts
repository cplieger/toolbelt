import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import type { TestProject } from "vitest/node";

declare module "vitest" {
  export interface ProvidedContext {
    /** The address of the test server. */
    engine: string;
  }
}

/** Starts the test server SSE_FIXTURE names and stops it after the run. */
export default async function setup(project: TestProject): Promise<(() => void) | undefined> {
  const binary = process.env["SSE_FIXTURE"] ?? "";
  if (binary === "") {
    return undefined;
  }
  const child = spawn(binary, [], { stdio: ["ignore", "pipe", "inherit"] });
  const url = await new Promise<string>((resolve, reject) => {
    child.on("error", reject);
    child.on("exit", (code) => {
      reject(new Error(`the test server ended with ${String(code)} before it listened`));
    });
    createInterface(child.stdout).on("line", (line) => {
      resolve(line.replace(/^LISTEN /, ""));
    });
  });
  project.provide("engine", url);
  return () => {
    child.kill("SIGTERM");
  };
}
