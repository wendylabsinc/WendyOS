package displayregistration

import (
  "errors"
  "math"

  "github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

const (
  openFloor byte = iota + 1
  chair
  solid
  wall
)

const (
  cellSize = .1 // metres
  directions = 90
  rayLimit = 30 // three metres of nearby surfaces
  radians = 2*math.Pi/directions
)

// RoomMatcher is a read-only index of likely views of the saved room.
// It is used only for the marker, never for planning or obstacle checks.
type RoomMatcher struct {
  FloorY float64
  views []viewpoint
}

type viewpoint struct {
  at sitenav.Point
  wall, solid, chair [directions]uint8
}

type floorPlan struct {
  origin sitenav.Point
  width,height int
  cells []byte
  budget int
}

var errDisplayPlan = errors.New("room geometry is not suitable for a display estimate")

func NewRoomMatcher(m sitenav.RoomMap, furniture []sitenav.Triangle, chairs []sitenav.ChairVolume) (*RoomMatcher, error) {
  floor, walls := m.DisplaySection()
  if len(floor)==0 || len(walls)==0 || len(furniture)>10000 { return nil,errDisplayPlan }
  if _,err:=(sitenav.LayeredRoom{}).WithChairs(chairs);err!=nil{return nil,err}
  lo,hi:=floor[0][0],floor[0][0]
  for _,triangle:=range floor {
    for _,p:=range triangle {
      lo.X,lo.Y=min(lo.X,p.X),min(lo.Y,p.Y)
      hi.X,hi.Y=max(hi.X,p.X),max(hi.Y,p.Y)
    }
  }
  g:=floorPlan{origin:sitenav.Point{X:lo.X-cellSize,Y:lo.Y-cellSize},
    width:int(math.Ceil((hi.X-lo.X)/cellSize))+3,height:int(math.Ceil((hi.Y-lo.Y)/cellSize))+3,budget:4_000_000}
  if g.width*g.height>80_000 {return nil,errDisplayPlan}
  g.cells=make([]byte,g.width*g.height)
  for _,t:=range floor { if !g.fill(t,openFloor) {return nil,errDisplayPlan} }
  for _,t:=range furniture {
    var p [3]sitenav.Point
    for i,v:=range t {
      if !(math.Abs(v.X)<=1000&&math.Abs(v.Y)<=1000&&math.Abs(v.Z)<=1000) {return nil,errDisplayPlan}
      p[i]=sitenav.Point{X:v.X,Y:-v.Z}
    }
    if min(t[0].Y,t[1].Y,t[2].Y)>m.FloorY+.53 || max(t[0].Y,t[1].Y,t[2].Y)<m.FloorY-.12 {continue}
    if !g.fill(p,solid) {return nil,errDisplayPlan}
  }
  for _,b:=range chairs {
    if b.Bottom>m.FloorY+.53 || b.Top<m.FloorY-.12 {continue}
    sn,cs:=math.Sincos(b.Yaw)
    corner:=func(x,y float64)sitenav.Point{
      return sitenav.Point{X:b.X+cs*x-sn*y,Y:-b.Z+sn*x+cs*y}
    }
    a,z:=corner(-b.HalfLength,-b.HalfWidth),corner(b.HalfLength,b.HalfWidth)
    for _,sign:=range []float64{-1,1}{
      if !g.fill([3]sitenav.Point{a,z,corner(sign*b.HalfLength,-sign*b.HalfWidth)},chair) {return nil,errDisplayPlan}
    }
  }
  // These samples come from cutting vertical triangles in the saved
  // architecture. Unlike a box projection this preserves door openings.
  for _,p:=range walls {
    x,y:=int(math.Round((p.X-g.origin.X)/cellSize)),int(math.Round((p.Y-g.origin.Y)/cellSize))
    if x>=0 && x<g.width && y>=0 && y<g.height {g.cells[y*g.width+x]=wall}
  }
  views:=g.sightlines()
  if len(views)==0{return nil,errDisplayPlan}
  return &RoomMatcher{m.FloorY,views},nil
}

func (g *floorPlan) fill(t [3]sitenav.Point,kind byte) bool {
  for i,p:=range t {
    t[i]=sitenav.Point{X:(p.X-g.origin.X)/cellSize,Y:(p.Y-g.origin.Y)/cellSize}
  }
  a,b,c:=t[0],t[1],t[2]
  bx,by,cx,cy:=b.X-a.X,b.Y-a.Y,c.X-a.X,c.Y-a.Y
  area:=bx*cy-by*cx
  if math.Abs(area)<1e-6{return true}
  left,right:=max(1,int(math.Ceil(min(a.X,b.X,c.X)-1e-6))),min(g.width-2,int(math.Floor(max(a.X,b.X,c.X)+1e-6)))
  bottom,top:=max(1,int(math.Ceil(min(a.Y,b.Y,c.Y)-1e-6))),min(g.height-2,int(math.Floor(max(a.Y,b.Y,c.Y)+1e-6)))
  if left>right || bottom>top{return true}
  g.budget-=(right-left+1)*(top-bottom+1)
  if g.budget<0 {return false}
  for y:=bottom;y<=top;y++{
    for x:=left;x<=right;x++{
      dx,dy:=float64(x)-a.X,float64(y)-a.Y
      u,v:=(dx*cy-dy*cx)/area,(dy*bx-dx*by)/area
      if u>=-1e-5 && v>=-1e-5 && u+v<=1.00001 {
        i:=y*g.width+x
        if kind==openFloor||g.cells[i]!=0 {
          g.cells[i]=max(g.cells[i],kind)
        }
      }
    }
  }
  return true
}

func (g floorPlan) fits(at int) bool {
  if g.cells[at]!=openFloor{return false}
  for j:=-2;j<=2;j++{
    for i:=-2;i<=2;i++{
      k:=g.cells[at+j*g.width+i]
      if k!=openFloor && k!=chair{return false}
    }
  }
  return true
}

func (g floorPlan) sightlines() []viewpoint {
  var rays [directions][rayLimit]int
  for j:=range rays {
    s,c:=math.Sincos(float64(j)*radians)
    for k:=range rays[j]{
      d:=float64(k+1)
      rays[j][k]=int(math.Round(d*c))+g.width*int(math.Round(d*s))
    }
  }
  var out []viewpoint
  for y:=2;y<g.height-2;y+=2 {
    for x:=2;x<g.width-2;x+=2{
      at:=y*g.width+x
      if !g.fits(at){continue}
      v:=viewpoint{at:sitenav.Point{X:g.origin.X+cellSize*float64(x),Y:g.origin.Y+cellSize*float64(y)}}
      for j,ray:=range rays{
        v.wall[j],v.solid[j],v.chair[j]=rayLimit,rayLimit,rayLimit
        // Every ray hits the one-cell plan border before leaving the array.
        for k,offset:=range ray{
          kind:=g.cells[at+offset]
          if kind==openFloor {continue}
          d:=uint8(k+1)
          v.chair[j]=min(v.chair[j],d)
          if kind==chair{continue}
          v.solid[j]=min(v.solid[j],d)
          if kind==solid{continue}
          v.wall[j]=d
          break
        }
      }
      out=append(out,v)
    }
  }
  return out
}
