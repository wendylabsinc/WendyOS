#include "SiteLocalization.cpp"

// Match the existing assumed-lens path while retaining learned correspondences.
// estimated=true keeps lens-uncertainty and held-out geometry checks enabled.
extern "C" WSLocalization HouseSolveWithNominalLens(
    const double *xyz, const double *uv, int32_t count,
    int32_t width, int32_t height, const double *lens) {
    return solveCamera(xyz, uv, count, width, height, lens, true);
}

// RGB and depth from the exported oriented Gaussian discs. Camera +Z is forward.
// Outputs linear-light alpha compositing; invalid/ambiguous depth remains zero.
extern "C" int HouseRenderGaussians(const double *splats, int count,
    const double *worldFromCamera, const double *lens, int w, int h,
    uint8_t *rgb, float *depth, float *opacity) {
  if (!splats || !worldFromCamera || !lens || !rgb || !depth || !opacity ||
      count < 1 || count > 100000 || w < 32 || h < 32 || w > 2048 || h > 2048) return -1;
  try {
    cv::Matx33d R; cv::Vec3d t;
    for (int i=0;i<3;i++) {t[i]=worldFromCamera[i*4+3];for(int j=0;j<3;j++)R(i,j)=worldFromCamera[j*4+i];}
    struct Disc {cv::Vec3d p,n,color; double sigma;};
    std::vector<Disc> discs;
    for(int i=0;i<count;i++) {
      const double *s=splats+i*10;
      cv::Vec3d p=R*(cv::Vec3d(s[0],s[1],s[2])-t),n=R*cv::Vec3d(s[3],s[4],s[5]);
      if(p[2]<.15 || p[2]>30)continue;
      cv::Vec3d color;
      for(int c=0;c<3;c++)color[c]=s[7+c]<=.04045?s[7+c]/12.92:std::pow((s[7+c]+.055)/1.055,2.4);
      discs.push_back({p,n,color,s[6]});
    }
    std::sort(discs.begin(),discs.end(),[](auto&a,auto&b){return a.p[2]<b.p[2];});
    std::vector<cv::Vec3d> colors(w*h,cv::Vec3d(0,0,0));
    std::vector<double> dz(w*h,0),dzz(w*h,0);
    std::fill(opacity,opacity+w*h,0.f); std::fill(depth,depth+w*h,0.f);
    for(auto &s:discs) {
      double z=s.p[2],u=lens[0]*s.p[0]/z+lens[2],v=lens[1]*s.p[1]/z+lens[3];
      cv::Vec3d jx(lens[0]/z,0,-lens[0]*s.p[0]/(z*z)),jy(0,lens[1]/z,-lens[1]*s.p[1]/(z*z));
      double a=s.sigma*s.sigma*(jx.dot(jx)-.96*std::pow(jx.dot(s.n),2))+.25;
      double b=s.sigma*s.sigma*(jx.dot(jy)-.96*jx.dot(s.n)*jy.dot(s.n));
      double c=s.sigma*s.sigma*(jy.dot(jy)-.96*std::pow(jy.dot(s.n),2))+.25;
      double det=a*c-b*b;if(det<=0)continue;
      int rx=std::min(128,int(std::ceil(3*std::sqrt(a)))),ry=std::min(128,int(std::ceil(3*std::sqrt(c))));
      int x0=std::max(0,int(u)-rx),x1=std::min(w-1,int(u)+rx),y0=std::max(0,int(v)-ry),y1=std::min(h-1,int(v)+ry);
      for(int y=y0;y<=y1;y++)for(int x=x0;x<=x1;x++) {
        double dx=x-u,dy=y-v,r2=(c*dx*dx-2*b*dx*dy+a*dy*dy)/det;if(r2>9)continue;
        int index=y*w+x;double weight=(1-opacity[index])*.97*std::exp(-.5*r2);if(weight<.0001)continue;
        double den=s.n.dot(cv::Vec3d((x-lens[2])/lens[0],(y-lens[3])/lens[1],1));
        double surface=std::abs(den)>.1?s.n.dot(s.p)/den:z;
        if(surface<.15 || std::abs(surface-z)>3*s.sigma)surface=z;
        colors[index]+=s.color*weight;dz[index]+=surface*weight;dzz[index]+=surface*surface*weight;opacity[index]+=float(weight);
      }
    }
    int valid=0;
    for(int i=0;i<w*h;i++) {
      double alpha=opacity[i],z=alpha>0?dz[i]/alpha:0,variance=alpha>0?std::max(0.,dzz[i]/alpha-z*z):0;
      if(alpha>=.75 && variance<std::pow(.025+.005*z,2)){depth[i]=float(z);valid++;}
      for(int c=0;c<3;c++){
        double linear=colors[i][c]+(1-alpha)*.02;
        double srgb=linear<=.0031308?linear*12.92:1.055*std::pow(linear,1/2.4)-.055;
        rgb[i*3+c]=uint8_t(std::clamp(std::round(srgb*255),0.,255.));
      }
    }
    return valid;
  } catch(...) {return -2;}
}
