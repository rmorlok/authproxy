import{t as e}from"./chunk-JWPE2WC7.A3RzWITa.js";import{f as t}from"./mermaid.core.CJ6qcHGd.js";import{i as n}from"./chunk-75Z2AOVW.BMiuSmsD.js";import{H as r,K as i,U as o,a,b,c,f,v,w,y}from"./chunk-DU6HZSFF.29C9AptD.js";import{m}from"./src.BDb2FwIq.js";import{n as p}from"./chunk-Y2CYZVJY.DsF7k-Jl.js";import{n as h}from"./mermaid-parser.core.Dp5gQOGN.js";var g=f.packet,_=class{constructor(){this.packet=[],this.setAccTitle=o,this.getAccTitle=y,this.setDiagramTitle=i,this.getDiagramTitle=w,this.getAccDescription=v,this.setAccDescription=r}static{p(this,`PacketDB`)}getConfig(){let e=n({...g,...b().packet});return e.showBits&&(e.paddingY+=10),e}getPacket(){return this.packet}pushWord(e){e.length>0&&this.packet.push(e)}clear(){a(),this.packet=[]}},u=1e4,l=p((t,n)=>{e(t,n);let r=-1,i=[],o=1,{bitsPerRow:a}=n.getConfig();for(let{start:e,end:b,bits:c,label:f}of t.blocks){if(e!==void 0&&b!==void 0&&b<e)throw Error(`Packet block ${e} - ${b} is invalid. End must be greater than start.`);if((e??=r+1)!==r+1)throw Error(`Packet block ${e} - ${b??e} is not contiguous. It should start from ${r+1}.`);if(c===0)throw Error(`Packet block ${e} is invalid. Cannot have a zero bit field.`);for(b??=e+(c??1)-1,c??=b-e+1,r=b,m.debug(`Packet block ${e} - ${r} with label ${f}`);i.length<=a+1&&n.getPacket().length<u;){let[t,r]=s({start:e,end:b,bits:c,label:f},o,a);if(i.push(t),t.end+1===o*a&&(n.pushWord(i),i=[],o++),!r)break;({start:e,end:b,bits:c,label:f}=r)}}n.pushWord(i)},`populate`),s=p((e,t,n)=>{if(e.start===void 0)throw Error(`start should have been set during first phase`);if(e.end===void 0)throw Error(`end should have been set during first phase`);if(e.start>e.end)throw Error(`Block start ${e.start} is greater than block end ${e.end}.`);if(e.end+1<=t*n)return[e,void 0];let r=t*n-1,i=t*n;return[{start:e.start,end:r,label:e.label,bits:r-e.start},{start:i,end:e.end,label:e.label,bits:e.end-i}]},`getNextFittingBlock`),x={parser:{yy:void 0},parse:p(async e=>{let t=await h(`packet`,e),n=x.parser?.yy;if(!(n instanceof _))throw Error(`parser.parser?.yy was not a PacketDB. This is due to a bug within Mermaid, please report this issue at https://github.com/mermaid-js/mermaid/issues.`);m.debug(t),l(t,n)},`parse`)},S=p((e,n,r,i)=>{let o=i.db,a=o.getConfig(),{rowHeight:b,paddingY:f,bitWidth:v,bitsPerRow:w}=a,y=o.getPacket(),m=o.getDiagramTitle(),p=b+f,h=p*(y.length+1)-(m?0:b),g=v*w+2,_=t(n);_.attr(`viewBox`,`0 0 ${g} ${h}`),c(_,h,g,a.useMaxWidth);for(let[e,t]of y.entries())C(_,t,e,a);_.append(`text`).text(m).attr(`x`,g/2).attr(`y`,h-p/2).attr(`dominant-baseline`,`middle`).attr(`text-anchor`,`middle`).attr(`class`,`packetTitle`)},`draw`),C=p((e,t,n,{rowHeight:r,paddingX:i,paddingY:o,bitWidth:a,bitsPerRow:b,showBits:c})=>{let f=e.append(`g`),v=n*(r+o)+o;for(let e of t){let t=e.start%b*a+1,n=(e.end-e.start+1)*a-i;if(f.append(`rect`).attr(`x`,t).attr(`y`,v).attr(`width`,n).attr(`height`,r).attr(`class`,`packetBlock`),f.append(`text`).attr(`x`,t+n/2).attr(`y`,v+r/2).attr(`class`,`packetLabel`).attr(`dominant-baseline`,`middle`).attr(`text-anchor`,`middle`).text(e.label),!c)continue;let o=e.end===e.start,w=v-2;f.append(`text`).attr(`x`,t+(o?n/2:0)).attr(`y`,w).attr(`class`,`packetByte start`).attr(`dominant-baseline`,`auto`).attr(`text-anchor`,o?`middle`:`start`).text(e.start),o||f.append(`text`).attr(`x`,t+n).attr(`y`,w).attr(`class`,`packetByte end`).attr(`dominant-baseline`,`auto`).attr(`text-anchor`,`end`).text(e.end)}},`drawWord`),d={draw:S},T={byteFontSize:`10px`,startByteColor:`black`,endByteColor:`black`,labelColor:`black`,labelFontSize:`12px`,titleColor:`black`,titleFontSize:`14px`,blockStrokeColor:`black`,blockStrokeWidth:`1`,blockFillColor:`#efefef`},E={parser:x,get db(){return new _},renderer:d,styles:p(({packet:e}={})=>{let t=n(T,e);return`
	.packetByte {
		font-size: ${t.byteFontSize};
	}
	.packetByte.start {
		fill: ${t.startByteColor};
	}
	.packetByte.end {
		fill: ${t.endByteColor};
	}
	.packetLabel {
		fill: ${t.labelColor};
		font-size: ${t.labelFontSize};
	}
	.packetTitle {
		fill: ${t.titleColor};
		font-size: ${t.titleFontSize};
	}
	.packetBlock {
		stroke: ${t.blockStrokeColor};
		stroke-width: ${t.blockStrokeWidth};
		fill: ${t.blockFillColor};
	}
	`},`styles`)};export{E as diagram};