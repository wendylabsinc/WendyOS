package displayregistration

import (
  "context"
  "math"

  "github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

// The map may be a rolling grid. Compare distances to nearby surfaces
// and *also* evidence of clear floor. Parallel walls alone are ambiguous.
type roomScan struct {
  edge, clear [directions]int
}

func (s *roomScan) collect(points []byte) bool {
  if len(points)==0 || len(points)%3!=0 || len(points)>300000 {return false}
  var hits, floor [directions][rayLimit+1]uint32
  for i:=0;i<len(points);i+=3{
    x,y,z:=float64(points[i])-128,float64(points[i+1])-128,int(points[i+2])-128
    d:=int(math.Round(math.Hypot(x,y)*(.05/cellSize)))
    if d<4||d>rayLimit {continue}
    b:=directions+int(math.Round(math.Atan2(y,x)/radians))
    for j:=b-1;j<=b+1;j++{
      if z>=-1&&z<=1 {floor[j%directions][d]++}
      if z>=3&&z<=15 {hits[j%directions][d]++}
    }
  }
  walls,floors:=0,0
  for j:=range directions{
    s.edge[j]=rayLimit
    for d:=4;d<=rayLimit;d++{
      n:=3*math.Sqrt(min(2.5,max(.5,float64(d)*cellSize)))
      if float64(hits[j][d])>n*1.1 {s.edge[j]=min(s.edge[j],d)}
      if float64(floor[j][d])>n*1.8 {s.clear[j]=d}
    }
    if s.edge[j]<rayLimit {walls++}
    if s.clear[j]>=6 {floors++}
  }
  return 4*walls>=directions && 5*floors>=3*directions
}

// Use tenths of a cell so identical fits have identical costs. Clear floor
// behind a wall is strong evidence against a view. Movable chairs are weaker.
type rayCost struct{ throughWall,throughSolid,miss uint8 }
type scanCosts [directions][rayLimit+1]rayCost
func (s *roomScan) costs() scanCosts {
  var costs scanCosts
  for i,edge:=range s.edge{
    floor:=min(s.clear[i],edge+1)
    for d:=range costs[i] {
      costs[i][d]=rayCost{
        throughWall:uint8(15*min(10,max(0,s.clear[i]-d-2))),
        throughSolid:uint8(10*min(8,max(0,floor-d-1))+5*min(8,max(floor-d,d-floor))),
        miss:uint8(10*min(10,max(edge-d,d-edge))),
      }
    }
  }
  return costs
}

func (v *viewpoint) compare(costs *scanCosts) (int,int) {
  best,offset:=math.MaxInt,0
  for start:=range directions {
    cost,k:=0,start
    for j:=range directions{
      table:=&costs[j]
      w,s,c:=table[v.wall[k]],table[v.solid[k]],table[v.chair[k]]
      cost+=int(w.throughWall)+int(s.throughSolid)+int(min(s.miss,c.miss+18,w.miss+22))
      if cost>=best {break}
      k++
      if k==directions{k=0}
    }
    if cost<best{best,offset=cost,start}
  }
  return best,offset
}

// RoomEstimate expresses an odometry-to-room rotation. Only an independent
// native alignment or an operator-confirmed fit can authorize a route.
type RoomEstimate struct{
  Position sitenav.Point
  Rotation float64
}

// Match consumes only a bounded set of five-centimetre XYZ triples relative
// to the robot and observed floor. It does not retain any part of the scan.
func (m *RoomMatcher) Match(ctx context.Context,points []byte)(RoomEstimate,bool){
  var none RoomEstimate
  var scan roomScan
  if ctx.Err()!=nil|| !scan.collect(points){return none,false}
  costs:=scan.costs()
  type fit struct{ cost,offset int; p sitenav.Point }
  best:=math.MaxInt
  candidates:=make([]fit,0,len(m.views))
  for i:=range m.views {
    if i%16==0 && ctx.Err()!=nil {return none,false}
    v:=&m.views[i]
    cost,offset:=v.compare(&costs)
    best=min(best,cost)
    candidates=append(candidates,fit{cost,offset,v.at})
  }
  // 95 cm average mismatch, and 8 cm around the best score.
  if best>95*directions{return none,false}
  var x,y,sn,cs,n float64
  nearby:=candidates[:0]
  for _,c:=range candidates{
    if c.cost>=best+8*directions{continue}
    nearby=append(nearby,c)
    x,y,n=x+c.p.X,y+c.p.Y,n+1
    s,k:=math.Sincos(float64(c.offset)*radians)
    sn,cs=sn+s,cs+k
  }
  if n==0 || math.Hypot(sn,cs)<.55*n{return none,false}
  mean:=sitenav.Point{X:x/n,Y:y/n}
  center,distance:=nearby[0],math.Inf(1)
  for _,c:=range nearby{
    d:=c.p.Distance(mean)
    // Never average across disconnected, competing locations.
    if d>.85{return none,false}
    if d<distance || (d==distance && c.cost<center.cost){center,distance=c,d}
  }
  if distance>.24 || ctx.Err()!=nil {return none,false}
  return RoomEstimate{center.p,math.Atan2(sn,cs)},true
}
