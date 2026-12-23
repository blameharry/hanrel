export default {
  poweredByHeader: false,
  images: {
    // The second is the egress fixture's private address: Next may fetch it,
    // hanrel's egress policy must not let it.
    remotePatterns: [
      { protocol: "https", hostname: "raw.githubusercontent.com", pathname: "/nodejs/**" },
      { protocol: "http", hostname: "10.214.0.2" },
      // A host of the app's choice that redirects to where the visitor says.
      { protocol: "http", hostname: "127.0.0.1", port: "3000", pathname: "/api/hop" },
    ],
    dangerouslyAllowLocalIP: true, // Next 16 has a check of its own, which would hide the policy
  },
};
