// An ES module (by package.json "type") with top-level await.
const answer = await Promise.resolve(42)
export const handler = async () => answer
