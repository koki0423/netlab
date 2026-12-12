export type Health = { web: string; agent?: string };

export async function getHealth(): Promise<Health> {
  const response = await fetch('/api/v1/health');
  if (!response.ok) throw new Error('health unavailable');
  const value: unknown = await response.json();
  if (typeof value !== 'object' || value === null || !('web' in value) || typeof value.web !== 'string' || ('agent' in value && typeof value.agent !== 'string')) {
    throw new Error('invalid health response');
  }
  return { web: value.web, agent: 'agent' in value ? value.agent as string : undefined };
}
