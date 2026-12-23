import { ApiError, call } from './api.ts'

export const passkeysWork = () => typeof PublicKeyCredential !== 'undefined' && 'parseRequestOptionsFromJSON' in PublicKeyCredential

async function ceremony<T>(run: () => Promise<Credential | null>, send: (c: unknown) => Promise<T>) {
  let c: Credential | null
  try {
    c = await run()
  } catch (e) {
    if (e instanceof DOMException && e.name === 'InvalidStateError') throw new ApiError(0, 'This device already has a passkey for your account.')
    throw new ApiError(0, 'The passkey prompt was closed or timed out. Try again.')
  }
  if (!c) throw new ApiError(0, 'No passkey was chosen.')
  return send((c as PublicKeyCredential).toJSON())
}

/** Signs in, or re-authenticates, with a passkey. */
export async function withPasskey<T>(path: '/auth/passkey' | '/auth/reauth/passkey') {
  const o = await call<{ publicKey: PublicKeyCredentialRequestOptionsJSON }>('POST', `${path}/begin`)
  return ceremony(() => navigator.credentials.get({ publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(o.publicKey) }), (c) => call<T>('POST', path, c))
}

export async function addPasskey(name: string) {
  const o = await call<{ publicKey: PublicKeyCredentialCreationOptionsJSON }>('POST', '/me/passkeys/begin')
  return ceremony(() => navigator.credentials.create({ publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(o.publicKey) }), (credential) => call('POST', '/me/passkeys', { name, credential }))
}
