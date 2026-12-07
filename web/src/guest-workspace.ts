import { PlatformError } from "../../sdk/typescript/src/index"

export const guestUser = "pock"
export const guestHome = "/home/" + guestUser
export const guestWorkspace = guestHome + "/workspace"

export async function listGuestWorkspace<T>(list: (path: string) => Promise<T>) {
  for (const path of [guestWorkspace, guestHome]) {
    try {
      return { path, page: await list(path) }
    } catch (error) {
      // Older taskctl guests report an unlistable directory with a single error code.
      if (!(error instanceof PlatformError) ||
        (error.code !== "NOT_FOUND" && error.code !== "FILE_NOT_FOUND" && error.code !== "ENOENT" &&
          error.code !== "GUEST_LIST_FAILED" && error.detail?.file_code !== "ENOENT")) throw error
    }
  }
  return { path: "/", page: await list("/") }
}
