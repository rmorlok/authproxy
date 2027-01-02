import{t as e}from"./chunk-JWPE2WC7.A3RzWITa.js";import{f as t}from"./mermaid.core.CJ6qcHGd.js";import{i as n}from"./chunk-75Z2AOVW.BMiuSmsD.js";import{D as r,H as i,K as a,U,a as s,b,c,f,v,w,y}from"./chunk-DU6HZSFF.29C9AptD.js";import{m}from"./src.BDb2FwIq.js";import{n as h}from"./chunk-Y2CYZVJY.DsF7k-Jl.js";import{n as g}from"./mermaid-parser.core.Dp5gQOGN.js";var _={showLegend:!0,ticks:5,max:null,min:0,graticule:`circle`},d=32,p={axes:[],curves:[],options:_},l=structuredClone(p),x=f.radar,S=h(()=>n({...x,...b().radar}),`getConfig`),C=h(()=>l.axes,`getAxes`),u=h(()=>l.curves,`getCurves`),T=h(()=>l.options,`getOptions`),E=h(e=>{l.axes=e.map(e=>({name:e.name,label:e.label??e.name}))},`setAxes`),D=h(e=>{l.curves=e.map(e=>({name:e.name,label:e.label??e.name,entries:O(e.entries)}))},`setCurves`),O=h(e=>{if(e[0].axis==null)return e.map(e=>e.value);let t=C();if(t.length===0)throw Error(`Axes must be populated before curves for reference entries`);return t.map(t=>{let n=e.find(e=>e.axis?.$refText===t.name);if(n===void 0)throw Error(`Missing entry for axis `+t.label);return n.value})},`computeCurveEntries`),k={getAxes:C,getCurves:u,getOptions:T,setAxes:E,setCurves:D,setOptions:h(e=>{let t=e.reduce((e,t)=>(e[t.name]=t,e),{});l.options={showLegend:t.showLegend?.value??_.showLegend,ticks:t.ticks?.value??_.ticks,max:t.max?.value??_.max,min:t.min?.value??_.min,graticule:t.graticule?.value??_.graticule},l.options.ticks>d&&(m.warn(`Radar diagram ticks (${l.options.ticks}) exceeds maximum allowed (${d}). Using ${d} instead.`),l.options.ticks=d)},`setOptions`),getConfig:S,clear:h(()=>{s(),l=structuredClone(p)},`clear`),setAccTitle:U,getAccTitle:y,setDiagramTitle:a,getDiagramTitle:w,getAccDescription:v,setAccDescription:i},A=h(t=>{e(t,k);let{axes:n,curves:r,options:i}=t;k.setAxes(n),k.setCurves(r),k.setOptions(i)},`populate`),j={parse:h(async e=>{let t=await g(`radar`,e);m.debug(t),A(t)},`parse`)},M=h((e,n,r,i)=>{let a=i.db,U=a.getAxes(),s=a.getCurves(),b=a.getOptions(),c=a.getConfig(),f=a.getDiagramTitle(),v=N(t(n),c),w=b.max??Math.max(...s.map(e=>Math.max(...e.entries))),y=b.min,m=Math.min(c.width,c.height)/2;P(v,U,m,b.ticks,b.graticule),F(v,U,m,c),I(v,U,s,y,w,b.graticule,c),z(v,s,b.showLegend,c),v.append(`text`).attr(`class`,`radarTitle`).text(f).attr(`x`,0).attr(`y`,-c.height/2-c.marginTop)},`draw`),N=h((e,t)=>{let n=t.width+t.marginLeft+t.marginRight,r=t.height+t.marginTop+t.marginBottom,i={x:t.marginLeft+t.width/2,y:t.marginTop+t.height/2};return c(e,r,n,t.useMaxWidth??!0),e.attr(`viewBox`,`0 0 ${n} ${r}`).attr(`overflow`,`visible`),e.append(`g`).attr(`transform`,`translate(${i.x}, ${i.y})`)},`drawFrame`),P=h((e,t,n,r,i)=>{if(i===`circle`)for(let t=0;t<r;t++){let i=n*(t+1)/r;e.append(`circle`).attr(`r`,i).attr(`class`,`radarGraticule`)}else if(i===`polygon`){let i=t.length;for(let a=0;a<r;a++){let U=n*(a+1)/r,s=t.map((e,t)=>{let n=2*t*Math.PI/i-Math.PI/2;return`${U*Math.cos(n)},${U*Math.sin(n)}`}).join(` `);e.append(`polygon`).attr(`points`,s).attr(`class`,`radarGraticule`)}}},`drawGraticule`),F=h((e,t,n,r)=>{let i=t.length;for(let a=0;a<i;a++){let U=t[a].label,s=2*a*Math.PI/i-Math.PI/2,b=Math.cos(s),c=Math.sin(s);e.append(`line`).attr(`x1`,0).attr(`y1`,0).attr(`x2`,n*r.axisScaleFactor*b).attr(`y2`,n*r.axisScaleFactor*c).attr(`class`,`radarAxisLine`);let f=b>.01?`start`:b<-.01?`end`:`middle`,v=c>.01?`hanging`:c<-.01?`auto`:`central`;e.append(`text`).text(U).attr(`x`,n*r.axisLabelFactor*b+4*b).attr(`y`,n*r.axisLabelFactor*c+4*c).attr(`text-anchor`,f).attr(`dominant-baseline`,v).attr(`class`,`radarAxisLabel`)}},`drawAxes`);function I(e,t,n,r,i,a,U){let s=t.length,b=Math.min(U.width,U.height)/2;n.forEach((t,n)=>{if(t.entries.length!==s)return;let c=t.entries.map((e,t)=>{let n=2*Math.PI*t/s-Math.PI/2,a=L(e,r,i,b);return{x:a*Math.cos(n),y:a*Math.sin(n)}});a===`circle`?e.append(`path`).attr(`d`,R(c,U.curveTension)).attr(`class`,`radarCurve-${n}`):a===`polygon`&&e.append(`polygon`).attr(`points`,c.map(e=>`${e.x},${e.y}`).join(` `)).attr(`class`,`radarCurve-${n}`)})}function L(e,t,n,r){return r*(Math.min(Math.max(e,t),n)-t)/(n-t)}function R(e,t){let n=e.length,r=`M${e[0].x},${e[0].y}`;for(let i=0;i<n;i++){let a=e[(i-1+n)%n],U=e[i],s=e[(i+1)%n],b=e[(i+2)%n],c={x:U.x+(s.x-a.x)*t,y:U.y+(s.y-a.y)*t},f={x:s.x-(b.x-U.x)*t,y:s.y-(b.y-U.y)*t};r+=` C${c.x},${c.y} ${f.x},${f.y} ${s.x},${s.y}`}return`${r} Z`}function z(e,t,n,r){if(!n)return;let i=(r.width/2+r.marginRight)*3/4,a=-(r.height/2+r.marginTop)*3/4;t.forEach((t,n)=>{let r=e.append(`g`).attr(`transform`,`translate(${i}, ${a+n*20})`);r.append(`rect`).attr(`width`,12).attr(`height`,12).attr(`class`,`radarLegendBox-${n}`),r.append(`text`).attr(`x`,16).attr(`y`,0).attr(`class`,`radarLegendText`).text(t.label)})}h(I,`drawCurves`),h(L,`relativeRadius`),h(R,`closedRoundCurve`),h(z,`drawLegend`);var B={draw:M},V=h((e,t)=>{let n=``;for(let r=0;r<e.THEME_COLOR_LIMIT;r++){let i=e[`cScale${r}`];n+=`
		.radarCurve-${r} {
			color: ${i};
			fill: ${i};
			fill-opacity: ${t.curveOpacity};
			stroke: ${i};
			stroke-width: ${t.curveStrokeWidth};
		}
		.radarLegendBox-${r} {
			fill: ${i};
			fill-opacity: ${t.curveOpacity};
			stroke: ${i};
		}
		`}return n},`genIndexStyles`),H=h(e=>{let t=r(),i=b(),a=n(t,i.themeVariables);return{themeVariables:a,radarOptions:n(a.radar,e)}},`buildRadarStyleOptions`),o={parser:j,db:k,renderer:B,styles:h(({radar:e}={})=>{let{themeVariables:t,radarOptions:n}=H(e);return`
	.radarTitle {
		font-size: ${t.fontSize};
		color: ${t.titleColor};
		dominant-baseline: hanging;
		text-anchor: middle;
	}
	.radarAxisLine {
		stroke: ${n.axisColor};
		stroke-width: ${n.axisStrokeWidth};
	}
	.radarAxisLabel {
		font-size: ${n.axisLabelFontSize}px;
		color: ${n.axisColor};
	}
	.radarGraticule {
		fill: ${n.graticuleColor};
		fill-opacity: ${n.graticuleOpacity};
		stroke: ${n.graticuleColor};
		stroke-width: ${n.graticuleStrokeWidth};
	}
	.radarLegendText {
		text-anchor: start;
		font-size: ${n.legendFontSize}px;
		dominant-baseline: hanging;
	}
	${V(t,n)}
	`},`styles`)};export{o as diagram};