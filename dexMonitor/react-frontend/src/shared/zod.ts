import { config, z } from 'zod';

// The dashboard's Content-Security-Policy forbids eval. Without this, zod probes for it and the browser reports a violation.
config({ jitless: true });

export { z };
