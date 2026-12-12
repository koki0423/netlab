export type ControlAttention='pending'|'degraded'|null;

export function operationAttention(operation:{status:string}|null|undefined):ControlAttention {
  if(operation?.status==='pending'||operation?.status==='degraded')return operation.status;
  return null;
}
