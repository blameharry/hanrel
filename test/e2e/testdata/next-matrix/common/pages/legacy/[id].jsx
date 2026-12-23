export function getStaticPaths() {
  return { paths: [{ params: { id: "built" } }], fallback: "blocking" };
}

export function getStaticProps({ params }) {
  return { props: { id: params.id, value: crypto.randomUUID() } };
}

export default function Page({ id, value }) {
  return <main>{`legacy ${id}=${value};`}</main>;
}
