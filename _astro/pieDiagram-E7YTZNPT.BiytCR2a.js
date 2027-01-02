import{t as e}from"./chunk-JWPE2WC7.A3RzWITa.js";import{f as t}from"./mermaid.core.CJ6qcHGd.js";import{i,p}from"./chunk-75Z2AOVW.BMiuSmsD.js";import{H,K as s,U as o,a,c,f,v,w,x,y}from"./chunk-DU6HZSFF.29C9AptD.js";import{t as h}from"./ordinal.BAxfPAgN.js";import{m}from"./src.BDb2FwIq.js";import{n as g}from"./chunk-Y2CYZVJY.DsF7k-Jl.js";import{t as _}from"./arc.16lahiq8.js";import{n}from"./mermaid-parser.core.Dp5gQOGN.js";import{t as r}from"./array.CqbSg4U3.js";import{n as b}from"./path.Cwv-xXJx.js";import{m as l}from"./dist.RlzXkj2-.js";function S(e,t){return t<e?-1:t>e?1:t>=e?0:NaN}function C(e){return e}var d=f.pie,T={sections:new Map,showData:!1,config:d},E=T.sections,D=T.showData,O=structuredClone(d),k={getConfig:g(()=>structuredClone(O),`getConfig`),clear:g(()=>{E=new Map,D=T.showData,a()},`clear`),setDiagramTitle:s,getDiagramTitle:w,setAccTitle:o,getAccTitle:y,setAccDescription:H,getAccDescription:v,addSection:g(({label:e,value:t})=>{if(t<0)throw Error(`"${e}" has invalid value: ${t}. Negative values are not allowed in pie charts. All slice values must be >= 0.`);E.has(e)||(E.set(e,t),m.debug(`added new section: ${e}, with value: ${t}`))},`addSection`),getSections:g(()=>E,`getSections`),setShowData:g(e=>{D=e},`setShowData`),getShowData:g(()=>D,`getShowData`)},A=g((t,i)=>{e(t,i),i.setShowData(t.showData),t.sections.map(i.addSection)},`populateDb`),j={parse:g(async e=>{let t=await n(`pie`,e);m.debug(t),A(t,k)},`parse`)},M=g(e=>`
  .pieCircle{
    stroke: ${e.pieStrokeColor};
    stroke-width : ${e.pieStrokeWidth};
    opacity : ${e.pieOpacity};
  }
  .pieCircle.highlighted{
    scale: 1.05;
    opacity: 1;
  }
  .pieCircle.highlightedOnHover:hover{
    transition-duration: 250ms;
    scale: 1.05;
    opacity: 1;
  }
  .pieOuterCircle{
    stroke: ${e.pieOuterStrokeColor};
    stroke-width: ${e.pieOuterStrokeWidth};
    fill: none;
  }
  .pieTitleText {
    text-anchor: middle;
    font-size: ${e.pieTitleTextSize};
    fill: ${e.pieTitleTextColor};
    font-family: ${e.fontFamily};
  }
  .slice {
    font-family: ${e.fontFamily};
    fill: ${e.pieSectionTextColor};
    font-size:${e.pieSectionTextSize};
    // fill: white;
  }
  .legend text {
    fill: ${e.pieLegendTextColor};
    font-family: ${e.fontFamily};
    font-size: ${e.pieLegendTextSize};
  }
`,`getStyles`),N=g(e=>{let t=[...e.values()].reduce((e,t)=>e+t,0),i=[...e.entries()].map(([e,t])=>({label:e,value:t})).filter(e=>e.value/t*100>=1);return function(){var e=C,t=S,i=null,p=b(0),H=b(l),s=b(0);function o(o){var a,c=(o=r(o)).length,f,v,w=0,x=Array(c),y=Array(c),h=+p.apply(this,arguments),m=Math.min(l,Math.max(-l,H.apply(this,arguments)-h)),g,_=Math.min(Math.abs(m)/c,s.apply(this,arguments)),n=_*(m<0?-1:1),b;for(a=0;a<c;++a)(b=y[x[a]=a]=+e(o[a],a,o))>0&&(w+=b);for(t==null?i!=null&&x.sort(function(e,t){return i(o[e],o[t])}):x.sort(function(e,i){return t(y[e],y[i])}),a=0,v=w?(m-c*n)/w:0;a<c;++a,h=g)f=x[a],b=y[f],g=h+(b>0?b*v:0)+n,y[f]={data:o[f],index:a,value:b,startAngle:h,endAngle:g,padAngle:_};return y}return o.value=function(t){return arguments.length?(e=typeof t==`function`?t:b(+t),o):e},o.sortValues=function(e){return arguments.length?(t=e,i=null,o):t},o.sort=function(e){return arguments.length?(i=e,t=null,o):i},o.startAngle=function(e){return arguments.length?(p=typeof e==`function`?e:b(+e),o):p},o.endAngle=function(e){return arguments.length?(H=typeof e==`function`?e:b(+e),o):H},o.padAngle=function(e){return arguments.length?(s=typeof e==`function`?e:b(+e),o):s},o}().value(e=>e.value).sort(null)(i)},`createPieArcs`),P={parser:j,db:k,renderer:{draw:g((e,H,s,o)=>{m.debug(`rendering pie chart
`+e);let a=o.db,f=x(),v=i(a.getConfig(),f.pie),w=t(H),y=w.append(`g`);y.attr(`transform`,`translate(225,225)`);let{themeVariables:g}=f,[n]=p(g.pieOuterStrokeWidth);n??=2;let r=v.legendPosition,b=v.textPosition,l=v.donutHole>0&&v.donutHole<=.9?v.donutHole:0,S=_().innerRadius(l*185).outerRadius(185),C=_().innerRadius(185*b).outerRadius(185*b),d=y.append(`g`);d.append(`circle`).attr(`cx`,0).attr(`cy`,0).attr(`r`,185+n/2).attr(`class`,`pieOuterCircle`);let T=a.getSections(),E=N(T),D=[g.pie1,g.pie2,g.pie3,g.pie4,g.pie5,g.pie6,g.pie7,g.pie8,g.pie9,g.pie10,g.pie11,g.pie12],O=0;T.forEach(e=>{O+=e});let k=E.filter(e=>(e.data.value/O*100).toFixed(0)!==`0`),A=h(D).domain([...T.keys()]);d.selectAll(`mySlices`).data(k).enter().append(`path`).attr(`d`,S).attr(`fill`,e=>A(e.data.label)).attr(`class`,e=>{let t=`pieCircle`;return v.highlightSlice===`hover`?t+=` highlightedOnHover`:v.highlightSlice===e.data.label&&(t+=` highlighted`),t}),d.selectAll(`mySlices`).data(k).enter().append(`text`).text(e=>(e.data.value/O*100).toFixed(0)+`%`).attr(`transform`,e=>`translate(`+C.centroid(e)+`)`).style(`text-anchor`,`middle`).attr(`class`,`slice`);let j=y.append(`text`).text(a.getDiagramTitle()).attr(`x`,0).attr(`y`,-200).attr(`class`,`pieTitleText`),M=[...T.entries()].map(([e,t])=>({label:e,value:t})),P=y.selectAll(`.legend`).data(M).enter().append(`g`).attr(`class`,`legend`);P.append(`rect`).attr(`width`,18).attr(`height`,18).style(`fill`,e=>A(e.label)).style(`stroke`,e=>A(e.label)),P.append(`text`).attr(`x`,22).attr(`y`,14).text(e=>a.getShowData()?`${e.label} [${e.value}]`:e.label);let F=Math.max(...P.selectAll(`text`).nodes().map(e=>e?.getBoundingClientRect().width??0)),I=450,L=490,R=M.length*22;switch(r){case`center`:P.attr(`transform`,(e,t)=>{let i=22*M.length/2,p=-F/2-22,H=t*22-i;return`translate(`+p+`,`+H+`)`});break;case`top`:I+=R,P.attr(`transform`,(e,t)=>`translate(${-F/2-22}, ${t*22-185})`),d.attr(`transform`,()=>`translate(0, ${R+22})`);break;case`bottom`:I+=R,P.attr(`transform`,(e,t)=>{let i=-F/2-22,p=t*22- -207;return`translate(`+i+`,`+p+`)`});break;case`left`:L+=22+F,P.attr(`transform`,(e,t)=>{let i=22*M.length/2;return`translate(-207,`+(t*22-i)+`)`}),d.attr(`transform`,()=>`translate(${F+18+4}, 0)`);break;default:L+=22+F,P.attr(`transform`,(e,t)=>{let i=22*M.length/2;return`translate(216,`+(t*22-i)+`)`})}let z=j.node()?.getBoundingClientRect().width??0,B=225-z/2,V=225+z/2,u=Math.min(0,B),U=Math.max(L,V)-u;w.attr(`viewBox`,`${u} 0 ${U} ${I}`),c(w,I,U,v.useMaxWidth)},`draw`)},styles:M};export{P as diagram};