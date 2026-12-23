import { draftMode } from "next/headers";

export const dynamic = "force-static";

export default async function Page() {
  return <main>{`draft=${(await draftMode()).isEnabled};${crypto.randomUUID()}`}</main>;
}
