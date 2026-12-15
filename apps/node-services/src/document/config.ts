import {
  windowsPowerShellEnv,
  windowsPowerShellPath,
} from "@linger/service-kit/windows-private";

export function readWindowsPowerShellConfig(
  environment: NodeJS.ProcessEnv = process.env,
) {
  return {
    executable: windowsPowerShellPath(environment),
    env: windowsPowerShellEnv(environment),
  };
}
