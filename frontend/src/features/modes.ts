export const modeLabels:Record<string,string>={endpoint:'端末モード',bridge:'中継モード',inline_bridge:'中継モード',inline_ingress:'中継モード'};
export const modeDescriptions:Record<string,string>={
  endpoint:'NetLab を動かす端末のインターフェースで、送信・受信を制御します。',
  bridge:'NetLab の 2 つのポートを使い、機器間の通信を中継・制御します。',
};
export function modeLabel(mode:string):string{return modeLabels[mode]??mode;}
