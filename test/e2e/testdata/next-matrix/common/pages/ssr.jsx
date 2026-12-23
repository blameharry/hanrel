export function getServerSideProps({ query }) {
  return { props: { q: query.q ?? "" } };
}

export default function Page({ q }) {
  return <main>{`ssr=${q};`}</main>;
}
