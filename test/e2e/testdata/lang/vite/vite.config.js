// Only a build puts the name in: the source must not pass for the result.
export default { plugins: [{ name: "hello", transformIndexHtml: (html) => html.replace("NAME", "vite") }] };
