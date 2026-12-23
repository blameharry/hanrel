export const revalidate = 2;

export default function Page() {
  return <main>{`isr=${crypto.randomUUID()};`}</main>;
}
